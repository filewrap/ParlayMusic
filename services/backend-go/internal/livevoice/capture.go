package livevoice

import (
	"log"
	"sync"
	"time"
)

// Captured Stream (audio/capture.py): inbound callback handling
// and consumer fan-out.
//
// The inbound ntgcalls callback runs on the native audio thread
// and only pushes frames into a bounded queue (no blocking
// work). A drain goroutine resamples each frame per consumer and
// delivers it in arrival order.

// ConsumerCallback receives resampled AudioChunks. Delivery is
// synchronous but must be fast; slow consumers lose audio to the
// bounded queue upstream, never block the call.
type ConsumerCallback func(chunk AudioChunk)

type captureConsumer struct {
	callback ConsumerCallback
	rate     int
	channels int
}

// CapturedStreamRegistry subscribes/unsubscribes consumers of
// the Captured Stream.
type CapturedStreamRegistry struct {
	mu        sync.Mutex
	consumers map[int]captureConsumer
	nextID    int
}

// NewCapturedStreamRegistry builds an empty registry.
func NewCapturedStreamRegistry() *CapturedStreamRegistry {
	return &CapturedStreamRegistry{consumers: map[int]captureConsumer{}}
}

// Subscribe registers a consumer at the given rate/channels and
// returns its unsubscribe token.
func (r *CapturedStreamRegistry) Subscribe(callback ConsumerCallback, rate, channels int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	token := r.nextID
	r.nextID++
	r.consumers[token] = captureConsumer{callback: callback, rate: rate, channels: channels}
	return token
}

// Unsubscribe removes a consumer by token.
func (r *CapturedStreamRegistry) Unsubscribe(token int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.consumers, token)
}

// Len is the consumer count.
func (r *CapturedStreamRegistry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.consumers)
}

func (r *CapturedStreamRegistry) snapshot() []captureConsumer {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]captureConsumer, 0, len(r.consumers))
	for _, c := range r.consumers {
		out = append(out, c)
	}
	return out
}

// AudioCaptureService owns the inbound raw callback and fans
// audio out to consumers.
type AudioCaptureService struct {
	resampler Resampler
	queue     *CaptureQueue
	registry  *CapturedStreamRegistry

	mu      sync.Mutex
	running bool
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewAudioCaptureService builds a capture service with a maxMs
// bounded queue (Parlay default 400 ms).
func NewAudioCaptureService(maxMs int) *AudioCaptureService {
	if maxMs <= 0 {
		maxMs = 400
	}
	return &AudioCaptureService{
		queue:    NewCaptureQueue(maxMs),
		registry: NewCapturedStreamRegistry(),
	}
}

// Registry exposes the consumer registry.
func (s *AudioCaptureService) Registry() *CapturedStreamRegistry { return s.registry }

// OnRecordedData is the ntgcalls inbound callback. It runs on
// the native audio thread and must not block. It tolerates
// unexpected frame sizes: it stores whatever arrived and lets
// the resampler handle the length.
func (s *AudioCaptureService) OnRecordedData(frame []byte) {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if !running || len(frame) == 0 {
		return
	}
	if len(frame) != CallFrameBytes {
		log.Printf("livevoice: unexpected inbound frame size: %d bytes", len(frame))
	}
	// Copy: the caller (cgo callback) owns the slice only for
	// the duration of the call.
	s.queue.Push(Pcm48kFrame{PCM: append([]byte(nil), frame...)})
}

// Start begins draining the queue to consumers.
func (s *AudioCaptureService) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return
	}
	s.running = true
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	go s.drain(s.stopCh, s.doneCh)
}

func (s *AudioCaptureService) drain(stopCh, doneCh chan struct{}) {
	defer close(doneCh)
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		frame, ok := s.queue.Pop()
		if !ok {
			select {
			case <-stopCh:
				return
			case <-time.After(5 * time.Millisecond):
			}
			continue
		}
		s.deliver(frame)
	}
}

func (s *AudioCaptureService) deliver(frame Pcm48kFrame) {
	consumers := s.registry.snapshot()
	if len(consumers) == 0 {
		return // discard when no consumer
	}
	for _, consumer := range consumers {
		chunk := s.resampler.CaptureTo(frame, consumer.rate, consumer.channels)
		func() {
			// A broken consumer must not kill capture.
			defer func() {
				if r := recover(); r != nil {
					log.Printf("livevoice: consumer callback panicked: %v; continuing", r)
				}
			}()
			consumer.callback(chunk)
		}()
	}
}

// Stop stops draining and releases buffers.
func (s *AudioCaptureService) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	stopCh, doneCh := s.stopCh, s.doneCh
	s.mu.Unlock()
	close(stopCh)
	<-doneCh
	s.queue.Clear()
}

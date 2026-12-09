package livevoice

import (
	"log"
	"sync"
	"time"
)

// Raw Audio Bridge (audio/bridge.py + audio/rawcall.py): composes
// capture, playback, and the raw-call adapter for one chat.
//
// In Parlay the adapter was py-tgcalls: play(ExternalMedia) for
// playout, record(RecordStream) for capture, a paced 10 ms pump
// pushing frames, INCOMING-frame forwarding (device-agnostic,
// own loopback dropped), participant join/leave, active-speaker
// detection via SSRC<->participant source, self-mute, and
// first-frame diagnostics. Here the same surface sits on the
// backend's ntgcalls cgo binding (internal/voice): the frames
// callback delivers inbound participant audio (playback mode —
// our own outgoing frames never arrive there, so loopback is
// dropped by construction), SetStreamSources(playback, speaker
// external) arms capture, and SendExternalFrame is the playout
// push the pump drives.
//
// One structural difference from Parlay: music playback does not
// enqueue into this bridge's buffer — the DSP feed pushes frames
// to ntgcalls directly. The bridge pump therefore only pulls and
// sends while the arbiter grants the output to the AI (the gate
// below); while music holds the output the pump idles and the
// music feed is the only frame pusher, so the two producers can
// never interleave frames into the external source.

// CallIO is the ntgcalls surface the bridge needs for one chat.
// The service implements it over voice.Manager.
type CallIO interface {
	// SendFrame pushes one 1920-byte 48 kHz stereo frame to the
	// call's external (microphone) source.
	SendFrame(chatID int64, frame []byte) error
	// SetCapture arms/disarms inbound capture (speaker external
	// source) for the chat.
	SetCapture(chatID int64, enabled bool) error
	// Mute/Unmute toggle our own outgoing stream.
	Mute(chatID int64) error
	Unmute(chatID int64) error
}

// Bridge owns one direction-pair of the raw path for a chat. It
// satisfies PlaybackTarget (the arbiter's sink) and the session
// manager's CapturedSource/PlaybackSink shapes.
type Bridge struct {
	chatID   int64
	io       CallIO
	capture  *AudioCaptureService
	playback *PlaybackService
	tracker  *SpeakerTracker

	// gate reports whether the AI currently holds the call
	// output; the pump sends only then. Nil gate = always send
	// (tests, single-producer use).
	gateMu sync.RWMutex
	gate   func() bool

	mu             sync.Mutex
	active         bool
	stopCh         chan struct{}
	doneCh         chan struct{}
	recordedFrames int64
	sentFrames     int64
	muted          bool
}

// NewBridge builds a bridge for chatID over io.
func NewBridge(chatID int64, io CallIO) *Bridge {
	return &Bridge{
		chatID:   chatID,
		io:       io,
		capture:  NewAudioCaptureService(400),
		playback: NewPlaybackService(),
		tracker:  NewSpeakerTracker(nil, nil),
	}
}

// ChatID is the bridge's chat.
func (b *Bridge) ChatID() int64 { return b.chatID }

// Tracker exposes the speaker/participant tracker.
func (b *Bridge) Tracker() *SpeakerTracker { return b.tracker }

// SetGate installs the arbiter gate for the playout pump.
func (b *Bridge) SetGate(gate func() bool) {
	b.gateMu.Lock()
	defer b.gateMu.Unlock()
	b.gate = gate
}

func (b *Bridge) gateOpen() bool {
	b.gateMu.RLock()
	gate := b.gate
	b.gateMu.RUnlock()
	return gate == nil || gate()
}

// Active reports whether the bridge is started.
func (b *Bridge) Active() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active
}

// --- Captured Stream (inbound) --------------------------------------

// Subscribe registers a captured-stream consumer.
func (b *Bridge) Subscribe(callback ConsumerCallback, rate, channels int) int {
	return b.capture.Registry().Subscribe(callback, rate, channels)
}

// Unsubscribe removes a captured-stream consumer.
func (b *Bridge) Unsubscribe(token int) {
	b.capture.Registry().Unsubscribe(token)
}

// OnInboundFrame is the ntgcalls frames-callback entry: one
// inbound participant frame with its SSRC. Runs on a native
// thread; it only records the speaker and queues the frame.
func (b *Bridge) OnInboundFrame(ssrc int64, pcm []byte) {
	b.tracker.NoteFrameSSRC(ssrc)
	b.mu.Lock()
	b.recordedFrames++
	n := b.recordedFrames
	b.mu.Unlock()
	if n == 1 {
		log.Printf("livevoice: chat %d first inbound frame forwarded (%d bytes)", b.chatID, len(pcm))
	} else if n%500 == 0 {
		log.Printf("livevoice: chat %d inbound frames forwarded: %d", b.chatID, n)
	}
	b.capture.OnRecordedData(pcm)
}

// --- Playback Sink (outbound) ---------------------------------------

// PlayChunk enqueues reply audio (any rate/channels).
func (b *Bridge) PlayChunk(chunk AudioChunk) { b.playback.EnqueueChunk(chunk) }

// PlayFrame enqueues audio already at the call format.
func (b *Bridge) PlayFrame(frame Pcm48kFrame) { b.playback.EnqueueFrame(frame) }

// MarkReady arms the playout jitter buffer (release a run
// shorter than the cushion).
func (b *Bridge) MarkReady() { b.playback.MarkReady() }

// Interrupt clears pending playback at once (AI interruption,
// arbiter handover).
func (b *Bridge) Interrupt() { b.playback.Flush() }

// QueuedBytes is the playout buffer depth.
func (b *Bridge) QueuedBytes() int { return b.playback.QueuedBytes() }

// --- self-mute --------------------------------------------------------

// Mute mutes our own outgoing stream. Degrades to a no-op when
// already muted; errors are logged, not fatal (Parlay rawcall
// self-mute semantics).
func (b *Bridge) Mute() {
	b.setMuted(true)
}

// Unmute unmutes our own outgoing stream.
func (b *Bridge) Unmute() {
	b.setMuted(false)
}

func (b *Bridge) setMuted(muted bool) {
	b.mu.Lock()
	if muted == b.muted {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	var err error
	if muted {
		err = b.io.Mute(b.chatID)
	} else {
		err = b.io.Unmute(b.chatID)
	}
	if err != nil {
		verb := "unmute"
		if muted {
			verb = "mute"
		}
		log.Printf("livevoice: chat %d self-%s failed: %v", b.chatID, verb, err)
		return
	}
	b.mu.Lock()
	b.muted = muted
	b.mu.Unlock()
}

// --- lifecycle --------------------------------------------------------

// Start arms capture and starts the paced playout pump. The call
// itself must already be joined (the service ensures it).
func (b *Bridge) Start() error {
	b.mu.Lock()
	if b.active {
		b.mu.Unlock()
		return errBridgeActive
	}
	b.mu.Unlock()
	b.capture.Start()
	if err := b.io.SetCapture(b.chatID, true); err != nil {
		b.capture.Stop()
		return err
	}
	b.mu.Lock()
	b.active = true
	b.stopCh = make(chan struct{})
	b.doneCh = make(chan struct{})
	stopCh, doneCh := b.stopCh, b.doneCh
	b.mu.Unlock()
	go b.pump(stopCh, doneCh)
	log.Printf("livevoice: chat %d raw audio bridge active", b.chatID)
	return nil
}

// Stop tears the bridge down and releases all buffers.
func (b *Bridge) Stop() {
	b.mu.Lock()
	if !b.active {
		b.mu.Unlock()
		return
	}
	b.active = false
	stopCh, doneCh := b.stopCh, b.doneCh
	recorded := b.recordedFrames
	b.mu.Unlock()
	close(stopCh)
	<-doneCh
	if err := b.io.SetCapture(b.chatID, false); err != nil {
		log.Printf("livevoice: chat %d disarm capture: %v", b.chatID, err)
	}
	b.capture.Stop()
	b.playback.Clear()
	log.Printf("livevoice: chat %d raw audio bridge stopped; buffers released (forwarded %d inbound frames)", b.chatID, recorded)
}

// pump is the paced raw-audio pump (rawcall._pump): one 10 ms
// frame per cycle, silence when the jitter buffer is priming or
// empty, only while the arbiter gate is open.
func (b *Bridge) pump(stopCh, doneCh chan struct{}) {
	defer close(doneCh)
	ticker := time.NewTicker(FrameMs * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		}
		if !b.gateOpen() {
			continue
		}
		data := b.playback.OnPlayedData(CallFrameBytes)
		if err := b.io.SendFrame(b.chatID, data); err != nil {
			log.Printf("livevoice: chat %d send_frame failed: %v", b.chatID, err)
			continue
		}
		b.mu.Lock()
		b.sentFrames++
		b.mu.Unlock()
	}
}

type bridgeError string

func (e bridgeError) Error() string { return string(e) }

const errBridgeActive = bridgeError("livevoice: bridge already active")

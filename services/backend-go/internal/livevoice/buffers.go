package livevoice

import "sync"

// Bounded buffers isolating the native audio thread from the Go
// side (audio/buffers.py). Both ntgcalls callbacks run on a native
// audio thread every 10 ms and must not block. These buffers are
// the hand-off: fixed maximum duration, thread-safe, non-blocking
// on the callback side.
//
// The PlaybackBuffer can run as a plain bounded byte queue
// (prebufferMs=0) or as a jitter buffer (prebufferMs>0). The
// jitter buffer delivers provider audio smoothly even when it
// arrives in bursts: it holds a small cushion before it starts
// draining, drains at the pump's steady rate, and re-arms (waits
// to refill the cushion) on an underrun instead of dribbling
// silence into the middle of a word. It never drops from the
// front on jitter; audio is discarded only at a high safety
// ceiling, so nothing is lost under normal conditions.

// CaptureQueue is a bounded FIFO of inbound frames; it drops the
// oldest on overflow. Used between the inbound callback
// (producer, native thread) and a consumer (Go side). It never
// blocks the producer.
type CaptureQueue struct {
	mu      sync.Mutex
	maxLen  int
	frames  []Pcm48kFrame
	dropped int64
}

// NewCaptureQueue builds a queue holding maxMs of 10 ms frames
// (default 400 ms in Parlay).
func NewCaptureQueue(maxMs int) *CaptureQueue {
	maxLen := maxMs / FrameMs
	if maxLen < 1 {
		maxLen = 1
	}
	return &CaptureQueue{maxLen: maxLen}
}

// Push enqueues one frame, evicting the oldest when full.
func (q *CaptureQueue) Push(frame Pcm48kFrame) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == q.maxLen {
		q.dropped++
		copy(q.frames, q.frames[1:])
		q.frames = q.frames[:len(q.frames)-1]
	}
	q.frames = append(q.frames, frame)
}

// Pop removes the oldest frame; ok=false when empty.
func (q *CaptureQueue) Pop() (Pcm48kFrame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return Pcm48kFrame{}, false
	}
	frame := q.frames[0]
	q.frames = q.frames[1:]
	return frame, true
}

// Clear drops every queued frame.
func (q *CaptureQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.frames = nil
}

// Len is the number of queued frames.
func (q *CaptureQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.frames)
}

// Dropped is the count of frames evicted on overflow.
func (q *CaptureQueue) Dropped() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// OverflowPolicy selects what PlaybackBuffer discards at its cap.
type OverflowPolicy string

const (
	OverflowDropOldest OverflowPolicy = "drop_oldest"
	OverflowDropNew    OverflowPolicy = "drop_new"
)

// PlaybackBuffer is a bounded byte buffer of 48 kHz stereo PCM
// waiting to be sent to the call. The outbound pump pulls exactly
// N bytes each cycle; when it cannot it gets silence. Two modes:
//
//   - Plain (prebufferMs=0): always ready; on a short read it
//     returns what it has padded with silence, and enforces the
//     maxMs cap with the drop policy.
//   - Jitter (prebufferMs>0): holds a cushion of at least
//     prebufferMs before it begins draining a run of audio. While
//     armed it serves real bytes and, on an underrun, disarms and
//     re-fills the cushion (a clean pause) so a burst-starved
//     stream never shatters mid-word. MarkReady forces arming so
//     a reply shorter than the cushion still plays out at its
//     turn boundary. Overflow never trims the front except at the
//     maxMs safety ceiling.
type PlaybackBuffer struct {
	mu             sync.Mutex
	maxBytes       int
	prebufferBytes int
	policy         OverflowPolicy
	buf            []byte
	armed          bool
}

// NewPlaybackBuffer builds a buffer capped at maxMs, with a
// prebufferMs jitter cushion (0 = plain mode).
func NewPlaybackBuffer(maxMs int, policy OverflowPolicy, prebufferMs int) *PlaybackBuffer {
	perMs := BytesPerMs(CallRate, CallChannels)
	if prebufferMs < 0 {
		prebufferMs = 0
	}
	b := &PlaybackBuffer{
		maxBytes:       perMs * maxMs,
		prebufferBytes: perMs * prebufferMs,
		policy:         policy,
	}
	// With no cushion the buffer is always ready to serve; with a
	// cushion it starts disarmed and arms once enough audio has
	// accumulated.
	b.armed = b.prebufferBytes == 0
	return b
}

// Enqueue appends one call-format frame, applying the overflow
// policy at the cap.
func (b *PlaybackBuffer) Enqueue(frame Pcm48kFrame) {
	data := frame.PCM
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf)+len(data) <= b.maxBytes {
		b.buf = append(b.buf, data...)
		return
	}
	if b.policy == OverflowDropNew {
		// Keep what fits, discard the rest of the new data.
		room := b.maxBytes - len(b.buf)
		if room > 0 {
			b.buf = append(b.buf, data[:room]...)
		}
		return
	}
	// DROP_OLDEST: append, then trim from the front to the cap.
	// In jitter mode maxBytes is a high safety ceiling, so this
	// only fires in pathological overflow, not on ordinary jitter.
	b.buf = append(b.buf, data...)
	if overflow := len(b.buf) - b.maxBytes; overflow > 0 {
		b.buf = append([]byte(nil), b.buf[overflow:]...)
	}
}

// MarkReady arms the jitter buffer now, releasing whatever is
// buffered. Used at a turn boundary so a reply shorter than the
// cushion still plays. No-op in plain mode.
func (b *PlaybackBuffer) MarkReady() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.prebufferBytes > 0 {
		b.armed = true
	}
}

// Take returns exactly n bytes; silence while priming or on an
// underrun.
func (b *PlaybackBuffer) Take(n int) []byte {
	if n <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.prebufferBytes > 0 {
		if !b.armed {
			if len(b.buf) >= b.prebufferBytes {
				b.armed = true
			} else {
				return make([]byte, n)
			}
		}
		if len(b.buf) < n {
			// Underrun: pause and re-fill the cushion rather
			// than chopping the current word. The buffered
			// tail is kept.
			b.armed = false
			return make([]byte, n)
		}
	}
	if len(b.buf) >= n {
		out := append([]byte(nil), b.buf[:n]...)
		b.buf = append([]byte(nil), b.buf[n:]...)
		return out
	}
	out := make([]byte, n)
	copy(out, b.buf)
	b.buf = nil
	return out
}

// Flush clears pending audio and re-primes the cushion.
func (b *PlaybackBuffer) Flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = nil
	b.armed = b.prebufferBytes == 0
}

// Len is the buffered byte count.
func (b *PlaybackBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buf)
}

// Silence returns n bytes of S16LE silence.
func Silence(n int) []byte {
	if n < 0 {
		n = 0
	}
	return make([]byte, n)
}

package livevoice

import (
	"log"
	"reflect"
	"sync"
)

// Audio Output Arbiter (audio/arbiter.py): grants the single call
// output to one producer at a time.
//
// The two producers, the AI voice pipeline (reply audio) and
// music playback (tracks), both want the one outbound path. The
// Arbiter grants the playback sink to exactly one AudioProducer,
// pauses the holder on handover, remembers it, and resumes it
// when the new holder releases. It flushes the buffer on every
// handover so no two producers' audio mixes, and serves silence
// (the buffer drains to silence on its own) when no producer
// holds the output. This enforces the strict mutual exclusion
// between the AI pipeline and music.
//
// Producers no longer enqueue to the playback sink directly.
// They enqueue through the Arbiter, which drops any audio from a
// producer that does not currently hold the output. Each producer
// hands the Arbiter a PlaybackHandle (satisfying the PlaybackSink
// shape) so existing producers keep their sink-shaped calls.

// AudioProducer is a source that can drive the call output and be
// paused/resumed by the Arbiter. The pause/resume contract is
// delegated to each producer: the Arbiter calls these hooks on
// handover and does not itself know how to pause a producer.
// Name identifies the producer in logs/status ("ai", "music").
type AudioProducer interface {
	Pause() error
	Resume() error
	Name() string
}

// PlaybackTarget is the single call output the Arbiter owns
// (satisfied by Bridge).
type PlaybackTarget interface {
	PlayChunk(chunk AudioChunk)
	PlayFrame(frame Pcm48kFrame)
	MarkReady()
	Interrupt()
}

// Arbiter is the single gate over the call output enforcing
// one-producer-at-a-time.
type Arbiter struct {
	// opMu serializes Acquire/Release/Forget. Producer hooks
	// (Pause/Resume) run under opMu but NOT under mu: the AI
	// producer's Pause flushes through its PlaybackHandle,
	// which takes mu for the gate check — holding mu across
	// the hook would self-deadlock on every music preempt.
	opMu   sync.Mutex
	mu     sync.Mutex
	target PlaybackTarget
	holder AudioProducer
	paused AudioProducer
}

// NewArbiter builds an arbiter over target.
func NewArbiter(target PlaybackTarget) *Arbiter {
	return &Arbiter{target: target}
}

// Holder is the producer currently holding the output, or nil.
func (a *Arbiter) Holder() AudioProducer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holder
}

// PausedProducer is the preempted producer waiting to resume, or
// nil.
func (a *Arbiter) PausedProducer() AudioProducer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.paused
}

func sameProducer(a, b AudioProducer) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Producers are pointer-shaped in practice; reflect guards
	// against a non-comparable dynamic type panicking the ==.
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

// Acquire grants the call output to producer, preempting any
// current holder. If another producer holds the output, it is
// paused and remembered so it can be resumed when producer
// releases. The buffer is flushed on handover so the previous
// producer's audio is not mixed.
func (a *Arbiter) Acquire(producer AudioProducer) error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	if sameProducer(a.holder, producer) {
		a.mu.Unlock()
		return nil
	}
	previous := a.holder
	if previous != nil {
		a.paused = previous
	}
	a.holder = producer
	a.mu.Unlock()
	if previous != nil {
		if err := previous.Pause(); err != nil {
			return err
		}
	}
	a.target.Interrupt()
	log.Printf("livevoice: call output granted to %s", producer.Name())
	return nil
}

// Release releases the call output held by producer. The buffer
// is flushed on handover, then, if a paused producer was
// remembered, it is resumed from where it paused. When nothing
// is remembered the output goes idle and the buffer drains to
// silence.
func (a *Arbiter) Release(producer AudioProducer) error {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	if !sameProducer(a.holder, producer) {
		a.mu.Unlock()
		return nil
	}
	resumed := a.paused
	a.paused = nil
	a.holder = resumed
	a.mu.Unlock()
	a.target.Interrupt()
	if resumed != nil {
		if err := resumed.Resume(); err != nil {
			return err
		}
		log.Printf("livevoice: call output resumed by %s", resumed.Name())
	} else {
		log.Printf("livevoice: call output released; now idle")
	}
	return nil
}

// ParkPaused records producer as the paused producer behind
// the current holder without pausing/resuming anything (the
// caller owns the producer's actual pause). It is a no-op when
// producer already holds the output or another producer is
// already parked. Used when music hands the output back to the
// AI while its track is still loaded: the track stays frozen
// behind the AI and the AI's release resumes it, instead of
// the loaded track being forgotten (never resumed on leave)
// or left playing under the AI.
func (a *Arbiter) ParkPaused(producer AudioProducer) {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if sameProducer(a.holder, producer) || a.paused != nil {
		return
	}
	a.paused = producer
}

// PlayChunk enqueues a chunk only if producer currently holds
// the output.
func (a *Arbiter) PlayChunk(producer AudioProducer, chunk AudioChunk) {
	a.mu.Lock()
	holds := sameProducer(a.holder, producer)
	a.mu.Unlock()
	if holds {
		a.target.PlayChunk(chunk)
	}
}

// PlayFrame enqueues a frame only if producer currently holds
// the output.
func (a *Arbiter) PlayFrame(producer AudioProducer, frame Pcm48kFrame) {
	a.mu.Lock()
	holds := sameProducer(a.holder, producer)
	a.mu.Unlock()
	if holds {
		a.target.PlayFrame(frame)
	}
}

// MarkReady arms the playout buffer only if producer currently
// holds the output.
func (a *Arbiter) MarkReady(producer AudioProducer) {
	a.mu.Lock()
	holds := sameProducer(a.holder, producer)
	a.mu.Unlock()
	if holds {
		a.target.MarkReady()
	}
}

// Flush flushes pending playback only if producer currently
// holds the output.
func (a *Arbiter) Flush(producer AudioProducer) {
	a.mu.Lock()
	holds := sameProducer(a.holder, producer)
	a.mu.Unlock()
	if holds {
		a.target.Interrupt()
	}
}

// HandleFor returns a sink-shaped handle a producer passes to its
// own machinery.
func (a *Arbiter) HandleFor(producer AudioProducer) *PlaybackHandle {
	return &PlaybackHandle{arbiter: a, producer: producer}
}

// PlaybackHandle is a per-producer view of the call output
// satisfying the PlaybackSink shape. Producers built against
// PlayChunk/Interrupt (such as the AI pipeline's
// ProviderSessionManager) hold one of these instead of the raw
// bridge, so their audio is gated by the Arbiter without code
// changes.
type PlaybackHandle struct {
	arbiter  *Arbiter
	producer AudioProducer
}

// PlayChunk enqueues through the arbiter gate.
func (h *PlaybackHandle) PlayChunk(chunk AudioChunk) {
	h.arbiter.PlayChunk(h.producer, chunk)
}

// PlayFrame enqueues through the arbiter gate.
func (h *PlaybackHandle) PlayFrame(frame Pcm48kFrame) {
	h.arbiter.PlayFrame(h.producer, frame)
}

// MarkReady arms the playout buffer through the arbiter gate.
func (h *PlaybackHandle) MarkReady() { h.arbiter.MarkReady(h.producer) }

// Interrupt flushes pending playback through the arbiter gate.
func (h *PlaybackHandle) Interrupt() { h.arbiter.Flush(h.producer) }

// Forget drops producer from holder/paused without resuming
// anything. Used when a session dies while preempted: the
// paused slot must not keep pointing at a dead producer, or a
// later music release would "resume" it and strand the output.
func (a *Arbiter) Forget(producer AudioProducer) {
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if sameProducer(a.holder, producer) {
		a.holder = nil
	}
	if sameProducer(a.paused, producer) {
		a.paused = nil
	}
}

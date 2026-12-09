package livevoice

import (
	"context"
	"log"
	"sync"
	"time"
)

// ProviderSessionManager (voice/session_manager.py): drives a
// VoiceProvider across the bridge.
//
// On engage it opens the provider session, subscribes to the
// Captured Stream as a 16 kHz mono consumer, forwards each
// captured chunk upstream, and drains the provider's reply
// events into the Playback Sink. On disengage it detaches and
// closes the session. Interruptions flush pending playback
// immediately; an unrecoverable session loss reports to the
// operator and disengages.
//
// Turn shaping (natural feel):
//   - Smoothing lives in the playout jitter buffer, not here.
//     The manager streams each reply chunk straight to the sink;
//     the jitter buffer holds a short cushion before draining
//     and re-fills it on an underrun, so bursty native-audio
//     replies play smoothly instead of shattering.
//   - Inter-turn gap. A short GapMs of silence is prepended to
//     each turn so the AI does not start speaking on top of the
//     user and the exchange feels paced. That silence also seeds
//     the jitter cushion.
//   - Turn boundary arming. At turn end the manager arms the
//     buffer (MarkReady) so a reply shorter than the cushion
//     still plays out promptly.
//
// This module is provider-agnostic (talks to VoiceProvider) and
// bridge-agnostic (talks to the CapturedSource / PlaybackSink
// shapes), so it is fully unit testable with fakes. Bridge
// satisfies both shapes structurally.

const (
	// SpeakingThrottle is the minimum interval between
	// AI-speaking announcements within one engaged session, so
	// repeated turns do not flood the chat.
	SpeakingThrottle = 30 * time.Second
	// GapMs is the silence prepended to each turn so replies
	// feel paced and do not begin on top of the user. This also
	// seeds the playout jitter cushion.
	GapMs = 200
)

// LossHandler is called when the pipeline disengages itself
// after an unrecoverable loss, so the app can report to the
// operator and reconcile session state. The argument is a
// human-readable reason.
type LossHandler func(reason string)

// SpeakingHandler is called when the AI first begins emitting
// reply audio for a turn (throttled), so the app can announce
// in-call that the AI is speaking.
type SpeakingHandler func()

// ReplyBoundaryHandler is called (unthrottled) on the first
// reply audio of every turn and again when the turn ends or is
// interrupted. The app uses these to unmute the assistant while
// the AI speaks and mute it in between, so participants do not
// hear dead air.
type ReplyBoundaryHandler func()

// CapturedSource is the inbound side of the bridge:
// subscribe/unsubscribe the Captured Stream.
type CapturedSource interface {
	Subscribe(callback ConsumerCallback, rate, channels int) int
	Unsubscribe(token int)
}

// PlaybackSink is the outbound side of the bridge: enqueue
// reply audio and flush.
type PlaybackSink interface {
	PlayChunk(chunk AudioChunk)
	Interrupt()
}

// readyMarker is the optional turn-boundary arming a sink may
// support.
type readyMarker interface {
	MarkReady()
}

// SessionHooks bundles the manager's callbacks; any may be nil.
type SessionHooks struct {
	OnLoss       LossHandler
	OnSpeaking   SpeakingHandler
	OnReplyStart ReplyBoundaryHandler
	OnReplyEnd   ReplyBoundaryHandler
}

// ProviderSessionManager bridges the Captured Stream to a
// VoiceProvider and back to playback.
type ProviderSessionManager struct {
	provider VoiceProvider
	source   CapturedSource
	sink     PlaybackSink
	hooks    SessionHooks

	mu            sync.Mutex
	token         int
	subscribed    bool
	engaged       bool
	turnAnnounced bool
	lastAnnounce  time.Time
	turnActive    bool
	speaker       string
	drainDone     chan struct{}
}

// NewProviderSessionManager builds a manager over provider,
// source and sink.
func NewProviderSessionManager(provider VoiceProvider, source CapturedSource, sink PlaybackSink, hooks SessionHooks) *ProviderSessionManager {
	return &ProviderSessionManager{provider: provider, source: source, sink: sink, hooks: hooks}
}

// Engaged reports whether the pipeline is engaged.
func (m *ProviderSessionManager) Engaged() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.engaged
}

// Speaking reports whether a reply turn is currently emitting.
func (m *ProviderSessionManager) Speaking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turnActive
}

// Engage opens the session and starts forwarding audio. It
// returns a *ProviderError if the session cannot be opened; the
// pipeline is left disengaged in that case.
func (m *ProviderSessionManager) Engage(ctx context.Context) error {
	m.mu.Lock()
	if m.engaged {
		m.mu.Unlock()
		return &ProviderError{Msg: "AI voice pipeline is already engaged."}
	}
	m.mu.Unlock()
	if err := m.provider.Open(ctx); err != nil {
		if _, ok := err.(*ProviderError); ok {
			return err
		}
		return &ProviderError{Msg: "could not open provider session", Err: err}
	}
	// Subscribe only after the session is open so audio is
	// forwarded only while a session exists.
	token := m.source.Subscribe(m.onCaptured, m.provider.InputRate(), 1)
	m.mu.Lock()
	m.token = token
	m.subscribed = true
	m.turnAnnounced = false
	m.lastAnnounce = time.Time{}
	m.turnActive = false
	m.speaker = ""
	m.drainDone = make(chan struct{})
	m.engaged = true
	done := m.drainDone
	m.mu.Unlock()
	go m.drainReplies(done)
	log.Printf("livevoice: AI voice pipeline engaged (transport=%s, model=%s)",
		m.provider.Transport(), m.provider.Model())
	return nil
}

// Disengage stops forwarding and closes the session.
func (m *ProviderSessionManager) Disengage() {
	m.mu.Lock()
	if !m.engaged {
		m.mu.Unlock()
		return
	}
	m.engaged = false
	done := m.drainDone
	m.mu.Unlock()
	m.detachSource()
	m.provider.Close()
	if done != nil {
		<-done
	}
	m.sink.Interrupt() // drop any half-played reply on teardown
	log.Printf("livevoice: AI voice pipeline disengaged")
}

func (m *ProviderSessionManager) detachSource() {
	m.mu.Lock()
	subscribed, token := m.subscribed, m.token
	m.subscribed = false
	m.mu.Unlock()
	if subscribed {
		m.source.Unsubscribe(token)
	}
}

// --- context injection ----------------------------------------------

// NoteContext sends arbitrary best-effort context text to the
// provider. Used for roster and speaker awareness: multiple
// participants share one mixed input stream, so the model
// cannot tell voices apart on its own.
func (m *ProviderSessionManager) NoteContext(text string) {
	if text == "" || !m.Engaged() {
		return
	}
	m.provider.SendContext(text)
}

// NoteSpeaker tells the provider who is currently speaking,
// best-effort. Repeated notes for the same speaker are dropped.
func (m *ProviderSessionManager) NoteSpeaker(name string) {
	if name == "" {
		return
	}
	m.mu.Lock()
	if name == m.speaker {
		m.mu.Unlock()
		return
	}
	m.speaker = name
	m.mu.Unlock()
	m.NoteContext("Abhi " + name + " bol rahe hain.")
}

// --- Captured Stream consumer ----------------------------------------

// onCaptured forwards one captured 16 kHz mono chunk to the
// provider. The resampler already delivered mono PCM at the
// provider input rate; it is sent straight through in small
// chunks.
func (m *ProviderSessionManager) onCaptured(chunk AudioChunk) {
	if !m.Engaged() || len(chunk.PCM) == 0 {
		return
	}
	m.provider.SendAudio(chunk.PCM)
}

// --- reply stream ------------------------------------------------------

func (m *ProviderSessionManager) drainReplies(done chan struct{}) {
	defer close(done)
	for event := range m.provider.Events() {
		m.handleEvent(event)
	}
	if !m.Engaged() {
		return // clean disengage closed the stream
	}
	if err := m.provider.Err(); err != nil {
		log.Printf("livevoice: provider reply stream ended: %v", err)
		m.handleLoss("provider session lost: " + plainReason(err))
		return
	}
	m.handleLoss("provider session lost")
}

func (m *ProviderSessionManager) handleEvent(event ReplyEvent) {
	switch event.Kind {
	case ReplyAudio:
		if len(event.PCM) > 0 {
			m.onTurnAudio(event.PCM)
		}
	case ReplyInterrupted:
		// Drop pending reply audio and stop playback at once.
		m.sink.Interrupt()
		m.endTurn()
	case ReplyTurnComplete:
		// Segment boundary; arm the jitter buffer so a short
		// reply still drains, then let it play out to silence
		// on its own.
		if marker, ok := m.sink.(readyMarker); ok {
			marker.MarkReady()
		}
		m.endTurn()
	}
}

func (m *ProviderSessionManager) onTurnAudio(pcm []byte) {
	m.mu.Lock()
	active := m.turnActive
	m.mu.Unlock()
	if !active {
		m.beginTurn()
	}
	m.announceSpeaking()
	m.emit(pcm)
}

// beginTurn starts a new reply turn: unmute, then a leading gap
// of silence.
func (m *ProviderSessionManager) beginTurn() {
	m.mu.Lock()
	m.turnActive = true
	m.mu.Unlock()
	// Signal reply start first so the app can unmute the
	// outgoing stream before any audio is queued, avoiding a
	// clipped opening.
	if m.hooks.OnReplyStart != nil {
		m.hooks.OnReplyStart()
	}
	if gap := msToBytes(m.provider.OutputRate(), GapMs); gap > 0 {
		m.emit(make([]byte, gap))
	}
}

func (m *ProviderSessionManager) endTurn() {
	m.mu.Lock()
	wasActive := m.turnActive
	m.turnActive = false
	m.turnAnnounced = false
	m.mu.Unlock()
	if wasActive && m.hooks.OnReplyEnd != nil {
		m.hooks.OnReplyEnd()
	}
}

// emit enqueues reply PCM at the provider output rate for
// playback. The playback resampler up-converts to the 48 kHz
// call boundary.
func (m *ProviderSessionManager) emit(pcm []byte) {
	m.sink.PlayChunk(AudioChunk{PCM: pcm, Rate: m.provider.OutputRate(), Channels: 1})
}

func (m *ProviderSessionManager) announceSpeaking() {
	m.mu.Lock()
	if m.turnAnnounced {
		m.mu.Unlock()
		return
	}
	m.turnAnnounced = true
	now := time.Now()
	if !m.lastAnnounce.IsZero() && now.Sub(m.lastAnnounce) < SpeakingThrottle {
		m.mu.Unlock()
		return
	}
	m.lastAnnounce = now
	m.mu.Unlock()
	if m.hooks.OnSpeaking != nil {
		m.hooks.OnSpeaking()
	}
}

// handleLoss reports an unrecoverable loss and disengages.
func (m *ProviderSessionManager) handleLoss(reason string) {
	m.mu.Lock()
	if !m.engaged {
		m.mu.Unlock()
		return
	}
	m.engaged = false
	m.mu.Unlock()
	log.Printf("livevoice: AI voice pipeline lost: %s", reason)
	m.detachSource()
	m.provider.Close()
	m.sink.Interrupt()
	if m.hooks.OnLoss != nil {
		m.hooks.OnLoss(reason)
	}
}

// msToBytes is the byte count of ms milliseconds of 16-bit mono
// PCM at rate Hz.
func msToBytes(rate, ms int) int {
	return rate * 2 * ms / 1000
}

// plainReason renders an error as a short operator-facing
// reason: no raw provider JSON, no credentials (provider errors
// never carry either by construction).
func plainReason(err error) string {
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

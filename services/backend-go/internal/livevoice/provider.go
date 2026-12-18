package livevoice

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Provider-agnostic voice interface (voice/provider.py).
//
// ProviderSessionManager depends on this interface, never on
// Gemini directly. Swapping to another real-time model means
// providing a different VoiceProvider implementation without
// touching capture or playback.
//
// All PCM crossing this boundary is 16-bit little-endian, mono,
// at the rate the implementation declares (InputRate /
// OutputRate).

// ProviderError is raised when a provider session cannot be
// opened or is lost unrecoverably. Quota marks the
// quota-exceeded class (RESOURCE_EXHAUSTED / 429 / close 1011
// with a quota reason): the fallback wrapper auto-retries those
// once on the other transport.
type ProviderError struct {
	Msg   string
	Quota bool
	Err   error
}

func (e *ProviderError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *ProviderError) Unwrap() error { return e.Err }

// IsQuota reports whether err is (or wraps) a quota-class
// provider failure.
func IsQuota(err error) bool {
	var pe *ProviderError
	return errors.As(err, &pe) && pe.Quota
}

// classifyQuota builds a ProviderError, marking the quota class
// when the reason text carries a quota signal.
func classifyQuota(msg string, err error) *ProviderError {
	text := msg
	if err != nil {
		text += " " + err.Error()
	}
	return &ProviderError{Msg: msg, Err: err, Quota: looksLikeQuota(text)}
}

func looksLikeQuota(text string) bool {
	t := strings.ToLower(text)
	for _, marker := range []string{
		"resource_exhausted", "resource exhausted", "quota",
		"429", "rate limit", "rate_limit", "too many requests",
	} {
		if strings.Contains(t, marker) {
			return true
		}
	}
	return false
}

// ResponseModality is how the provider should return its reply
// for a session.
type ResponseModality string

const (
	ModalityAudio ResponseModality = "audio"
	ModalityText  ResponseModality = "text"
)

// SessionConfiguration is the provider-agnostic session setup
// applied when the session opens: model, persona
// (SystemInstruction), voice, and response modality. Each
// provider maps these fields onto its own wire config and
// supplies its own default model.
type SessionConfiguration struct {
	Model             string
	SystemInstruction string
	Voice             string
	ResponseModality  ResponseModality
}

// ReplyEventKind is the kind of event a provider emits on its
// reply stream.
type ReplyEventKind string

const (
	// ReplyAudio carries a chunk of reply PCM at the provider
	// output rate.
	ReplyAudio ReplyEventKind = "audio"
	// ReplyTurnComplete: the current reply segment finished.
	ReplyTurnComplete ReplyEventKind = "turn_complete"
	// ReplyInterrupted: the model was interrupted; drop pending
	// audio.
	ReplyInterrupted ReplyEventKind = "interrupted"
)

// ReplyEvent is one event from a provider's reply stream. PCM
// carries bytes only for ReplyAudio events.
type ReplyEvent struct {
	Kind ReplyEventKind
	PCM  []byte
}

// AudioEvent builds an audio reply event.
func AudioEvent(pcm []byte) ReplyEvent { return ReplyEvent{Kind: ReplyAudio, PCM: pcm} }

// TurnCompleteEvent builds a turn-complete event.
func TurnCompleteEvent() ReplyEvent { return ReplyEvent{Kind: ReplyTurnComplete} }

// InterruptedEvent builds an interrupted event.
func InterruptedEvent() ReplyEvent { return ReplyEvent{Kind: ReplyInterrupted} }

// VoiceProvider is a real-time voice model accessed as a PCM-in
// / PCM-out stream.
//
// Lifecycle: Open establishes the session, SendAudio streams
// input PCM in low-latency chunks, Events yields reply audio
// and control signals until the session ends, and Close tears
// it down. Implementations must not persist input or reply
// audio.
type VoiceProvider interface {
	// InputRate is the sample rate (Hz) of the mono PCM the
	// provider expects as input.
	InputRate() int
	// OutputRate is the sample rate (Hz) of the mono reply PCM
	// the provider produces.
	OutputRate() int
	// Open opens the provider session. It returns a
	// *ProviderError on failure.
	Open(ctx context.Context) error
	// SendAudio sends one low-latency chunk of 16-bit LE mono
	// input PCM. Best-effort: a broken send is swallowed and
	// the receive loop owns reconnection.
	SendAudio(pcm []byte)
	// SendContext injects a text turn as context without
	// forcing a reply (speaker/roster awareness). Best-effort.
	// Both Gemini transports implement it — Parlay's SDK leg
	// silently lacked it; the raw-WebSocket API-key leg here
	// does not.
	SendContext(text string)
	// Events is the reply stream. It closes when the session
	// ends; Err then reports the unrecoverable loss (nil on a
	// clean Close).
	Events() <-chan ReplyEvent
	// Err is the terminal error after Events closes.
	Err() error
	// Close closes the session and releases provider resources.
	Close()
	// Transport names the leg ("token" | "apikey").
	Transport() string
	// Model is the model the open session actually runs (the
	// mint-response model on the token leg).
	Model() string
}

var errNotOpen = &ProviderError{Msg: "voice provider is not open"}

func providerErrorf(format string, args ...any) *ProviderError {
	return classifyQuota(fmt.Sprintf(format, args...), nil)
}

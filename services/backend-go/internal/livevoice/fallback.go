package livevoice

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
)

// FallbackVoiceProvider (voice/fallback.py): try a primary
// provider, fall back to a secondary.
//
// The live engine prefers the token/WebSocket transport
// (ephemeral token) but keeps the API-key transport as a safety
// net. This wrapper delegates the whole VoiceProvider contract
// to whichever provider opens successfully: it calls the
// primary's Open first and, only if that fails, tries the
// secondary. Legs whose credentials are missing are simply not
// candidates, so a deployment that configures only one
// transport still gets a working provider (and a clear
// ProviderError if that one fails).
//
// Two extensions over Parlay, both from the Hermes Live Voice
// lessons:
//   - Quota failure auto-retries the other transport once,
//     including mid-session: when the active leg dies with a
//     quota-class error, the wrapper opens the other leg and
//     keeps the reply stream going instead of dropping the
//     session. (Parlay never swapped mid-session.)
//   - A pinned transport preference (livevoice.transport =
//     token|apikey) disables open-time fallback — the pinned
//     leg is the only one tried at open — but the quota retry
//     still applies, so a pinned leg that exhausts quota does
//     not strand the call when the other leg is configured.
type FallbackVoiceProvider struct {
	candidates []VoiceProvider
	pinned     bool

	mu       sync.Mutex
	active   VoiceProvider
	termErr  error
	closed   bool
	retried  bool // the one quota retry has been spent
	events   chan ReplyEvent
	done     chan struct{}
	proxyOn  bool
	closeOne sync.Once
}

// NewFallbackVoiceProvider builds the wrapper over ordered
// candidates (nil entries skipped). No candidates is a
// ProviderError: no voice transport is configured.
func NewFallbackVoiceProvider(pinned bool, candidates ...VoiceProvider) (*FallbackVoiceProvider, error) {
	var kept []VoiceProvider
	for _, c := range candidates {
		if c != nil {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return nil, &ProviderError{Msg: "no voice transport is configured"}
	}
	return &FallbackVoiceProvider{
		candidates: kept,
		pinned:     pinned,
		events:     make(chan ReplyEvent, 64),
		done:       make(chan struct{}),
	}, nil
}

func (f *FallbackVoiceProvider) require() (VoiceProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		return nil, errNotOpen
	}
	return f.active, nil
}

// InputRate delegates to the active leg (16 kHz before open:
// both Gemini legs agree).
func (f *FallbackVoiceProvider) InputRate() int {
	if active, err := f.require(); err == nil {
		return active.InputRate()
	}
	return GeminiInputRate
}

// OutputRate delegates to the active leg (24 kHz before open).
func (f *FallbackVoiceProvider) OutputRate() int {
	if active, err := f.require(); err == nil {
		return active.OutputRate()
	}
	return GeminiOutputRate
}

// Transport names the active leg ("" before open).
func (f *FallbackVoiceProvider) Transport() string {
	if active, err := f.require(); err == nil {
		return active.Transport()
	}
	return ""
}

// Model is the active leg's effective model ("" before open).
func (f *FallbackVoiceProvider) Model() string {
	if active, err := f.require(); err == nil {
		return active.Model()
	}
	return ""
}

// Open tries the candidates in order (only the first when
// pinned) and starts the reply proxy on the winner.
func (f *FallbackVoiceProvider) Open(ctx context.Context) error {
	var errors []string
	for i, candidate := range f.candidates {
		if f.pinned && i > 0 {
			break
		}
		if err := candidate.Open(ctx); err != nil {
			errors = append(errors, err.Error())
			log.Printf("livevoice: voice transport %s failed to open: %v", candidate.Transport(), err)
			continue
		}
		f.mu.Lock()
		f.active = candidate
		f.mu.Unlock()
		f.startProxy()
		return nil
	}
	return classifyQuota("all voice transports failed to open: "+strings.Join(errors, "; "), nil)
}

// SendAudio delegates to the active leg.
func (f *FallbackVoiceProvider) SendAudio(pcm []byte) {
	if active, err := f.require(); err == nil {
		active.SendAudio(pcm)
	}
}

// SendContext delegates context injection to the active leg.
// Both Gemini legs support it, so speaker context works on
// either transport.
func (f *FallbackVoiceProvider) SendContext(text string) {
	if active, err := f.require(); err == nil {
		active.SendContext(text)
	}
}

// Events is the proxied reply stream; it survives the one
// quota retry swap.
func (f *FallbackVoiceProvider) Events() <-chan ReplyEvent { return f.events }

// Err is the terminal error after Events closes.
func (f *FallbackVoiceProvider) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.termErr
}

// Close tears down the active leg and the proxy.
func (f *FallbackVoiceProvider) Close() {
	f.closeOne.Do(func() {
		f.mu.Lock()
		f.closed = true
		active := f.active
		f.active = nil
		proxyOn := f.proxyOn
		f.mu.Unlock()
		close(f.done)
		if active != nil {
			active.Close()
		}
		if !proxyOn {
			close(f.events)
		}
	})
}

func (f *FallbackVoiceProvider) startProxy() {
	f.mu.Lock()
	if f.proxyOn {
		f.mu.Unlock()
		return
	}
	f.proxyOn = true
	f.mu.Unlock()
	go f.proxy()
}

// proxy forwards the active leg's events. When the leg ends
// with a quota error and the one retry is unspent, it opens
// the other candidate and keeps forwarding; any other ending
// closes the stream with the leg's error.
func (f *FallbackVoiceProvider) proxy() {
	defer close(f.events)
	for {
		active, err := f.require()
		if err != nil {
			return
		}
		for event := range active.Events() {
			select {
			case f.events <- event:
			case <-f.done:
				return
			}
		}
		f.mu.Lock()
		closed := f.closed
		f.mu.Unlock()
		if closed {
			return
		}
		legErr := active.Err()
		if legErr != nil && IsQuota(legErr) && f.quotaRetry(active) {
			continue
		}
		f.mu.Lock()
		if f.termErr == nil {
			f.termErr = legErr
		}
		f.mu.Unlock()
		return
	}
}

// quotaRetry opens the first candidate that is not the failed
// leg. It runs at most once per session.
func (f *FallbackVoiceProvider) quotaRetry(failed VoiceProvider) bool {
	f.mu.Lock()
	if f.retried {
		f.mu.Unlock()
		return false
	}
	f.retried = true
	f.mu.Unlock()
	for _, candidate := range f.candidates {
		if candidate == failed {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := candidate.Open(ctx)
		cancel()
		if err != nil {
			log.Printf("livevoice: quota retry on transport %s failed to open: %v", candidate.Transport(), err)
			continue
		}
		log.Printf("livevoice: quota failure on %s; retried on %s transport", failed.Transport(), candidate.Transport())
		f.mu.Lock()
		f.active = candidate
		f.mu.Unlock()
		failed.Close()
		return true
	}
	return false
}

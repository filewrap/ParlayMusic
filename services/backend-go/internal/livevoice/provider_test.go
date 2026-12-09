package livevoice

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeProvider is a scriptable VoiceProvider for fallback and
// session-manager tests.
type fakeProvider struct {
	transport string
	model     string
	openErr   error

	mu       sync.Mutex
	opened   bool
	closed   bool
	termErr  error
	audio    [][]byte
	contexts []string
	events   chan ReplyEvent
	once     sync.Once
}

func newFakeProvider(transport string) *fakeProvider {
	return &fakeProvider{transport: transport, model: "fake-model", events: make(chan ReplyEvent, 64)}
}

func (f *fakeProvider) InputRate() int    { return GeminiInputRate }
func (f *fakeProvider) OutputRate() int   { return GeminiOutputRate }
func (f *fakeProvider) Transport() string { return f.transport }
func (f *fakeProvider) Model() string     { return f.model }

func (f *fakeProvider) Open(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return f.openErr
	}
	f.opened = true
	return nil
}

func (f *fakeProvider) SendAudio(pcm []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audio = append(f.audio, append([]byte(nil), pcm...))
}

func (f *fakeProvider) SendContext(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contexts = append(f.contexts, text)
}

func (f *fakeProvider) Events() <-chan ReplyEvent { return f.events }

func (f *fakeProvider) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.termErr
}

func (f *fakeProvider) Close() {
	f.once.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		close(f.events)
	})
}

// die ends the leg with err (mid-session loss).
func (f *fakeProvider) die(err error) {
	f.mu.Lock()
	f.termErr = err
	f.mu.Unlock()
	f.Close()
}

func (f *fakeProvider) contextCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.contexts)
}

func quotaErr() error {
	return &ProviderError{Msg: "RESOURCE_EXHAUSTED: quota exceeded", Quota: true}
}

func TestFallbackPrimaryOpens(t *testing.T) {
	primary := newFakeProvider("token")
	secondary := newFakeProvider("apikey")
	fb, err := NewFallbackVoiceProvider(false, primary, secondary)
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if fb.Transport() != "token" {
		t.Fatalf("transport = %q, want token", fb.Transport())
	}
	fb.SendContext("Abhi Test bol rahe hain.")
	if primary.contextCount() != 1 {
		t.Fatal("context must reach the active leg")
	}
}

func TestFallbackOpenFailureFallsBack(t *testing.T) {
	primary := newFakeProvider("token")
	primary.openErr = errors.New("mint endpoint answered HTTP 403")
	secondary := newFakeProvider("apikey")
	fb, _ := NewFallbackVoiceProvider(false, primary, secondary)
	if err := fb.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	if fb.Transport() != "apikey" {
		t.Fatalf("transport = %q, want apikey", fb.Transport())
	}
	// Speaker context works on the fallback leg too.
	fb.SendContext("ctx")
	if secondary.contextCount() != 1 {
		t.Fatal("context must reach the apikey leg")
	}
}

func TestFallbackPinnedDoesNotFallBackAtOpen(t *testing.T) {
	primary := newFakeProvider("token")
	primary.openErr = errors.New("boom")
	secondary := newFakeProvider("apikey")
	fb, _ := NewFallbackVoiceProvider(true, primary, secondary)
	if err := fb.Open(context.Background()); err == nil {
		t.Fatal("pinned open must fail when the pinned leg fails")
	}
	secondary.mu.Lock()
	opened := secondary.opened
	secondary.mu.Unlock()
	if opened {
		t.Fatal("pinned mode must not open the other leg at open")
	}
}

func TestFallbackNoCandidates(t *testing.T) {
	if _, err := NewFallbackVoiceProvider(false, nil, nil); err == nil {
		t.Fatal("no candidates must error")
	}
}

func TestFallbackMidSessionQuotaRetryOnce(t *testing.T) {
	primary := newFakeProvider("token")
	secondary := newFakeProvider("apikey")
	fb, _ := NewFallbackVoiceProvider(false, primary, secondary)
	if err := fb.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	primary.events <- AudioEvent([]byte{1})
	primary.die(quotaErr())
	// First event from primary, then the swap keeps the stream
	// alive on secondary.
	select {
	case ev := <-fb.Events():
		if ev.Kind != ReplyAudio {
			t.Fatalf("event kind = %q", ev.Kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event from primary")
	}
	deadline := time.Now().Add(2 * time.Second)
	for fb.Transport() != "apikey" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fb.Transport() != "apikey" {
		t.Fatal("quota death must retry on the other transport")
	}
	secondary.events <- TurnCompleteEvent()
	select {
	case ev := <-fb.Events():
		if ev.Kind != ReplyTurnComplete {
			t.Fatalf("event kind = %q, want turn_complete", ev.Kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not survive the quota swap")
	}
	// Second quota death: the one retry is spent, stream ends
	// with the quota error.
	secondary.die(quotaErr())
	for range fb.Events() {
	}
	if !IsQuota(fb.Err()) {
		t.Fatalf("terminal err = %v, want quota", fb.Err())
	}
}

func TestFallbackNonQuotaLossDoesNotRetry(t *testing.T) {
	primary := newFakeProvider("token")
	secondary := newFakeProvider("apikey")
	fb, _ := NewFallbackVoiceProvider(false, primary, secondary)
	if err := fb.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	primary.die(errors.New("socket reset"))
	for range fb.Events() {
	}
	secondary.mu.Lock()
	opened := secondary.opened
	secondary.mu.Unlock()
	if opened {
		t.Fatal("non-quota loss must not open the other leg")
	}
	if fb.Err() == nil {
		t.Fatal("terminal err must be set")
	}
}

func TestIsQuotaClassification(t *testing.T) {
	if !IsQuota(classifyQuota("open failed", errors.New("HTTP 429 too many requests"))) {
		t.Fatal("429 must classify as quota")
	}
	if IsQuota(classifyQuota("open failed", errors.New("connection refused"))) {
		t.Fatal("connection refused is not quota")
	}
}

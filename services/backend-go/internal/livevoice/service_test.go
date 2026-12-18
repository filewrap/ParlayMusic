package livevoice

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

type fakeCall struct {
	mu           sync.Mutex
	ensured      int
	connected    bool
	capture      bool
	muted        bool
	frames       int
	musicLoaded  bool
	musicPauses  int
	musicResumes int
}

func (c *fakeCall) EnsureCall(context.Context, int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensured++
	c.connected = true
	return nil
}
func (c *fakeCall) CallConnected(int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}
func (c *fakeCall) SendFrame(int64, []byte) error {
	c.mu.Lock()
	c.frames++
	c.mu.Unlock()
	return nil
}
func (c *fakeCall) SetCapture(_ int64, enabled bool) error {
	c.mu.Lock()
	c.capture = enabled
	c.mu.Unlock()
	return nil
}
func (c *fakeCall) Mute(int64) error   { c.mu.Lock(); c.muted = true; c.mu.Unlock(); return nil }
func (c *fakeCall) Unmute(int64) error { c.mu.Lock(); c.muted = false; c.mu.Unlock(); return nil }
func (c *fakeCall) PauseMusic(int64) error {
	c.mu.Lock()
	c.musicPauses++
	c.mu.Unlock()
	return nil
}
func (c *fakeCall) ResumeMusic(int64) error {
	c.mu.Lock()
	c.musicResumes++
	c.mu.Unlock()
	return nil
}
func (c *fakeCall) MusicLoaded(int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.musicLoaded
}

func newTestService(call *fakeCall, provider *fakeProvider) (*Service, *map[int64]Prefs) {
	prefs := map[int64]Prefs{}
	svc := NewService(ServiceOptions{
		Config: EnvConfig{TokenURL: "https://mint.example/token", APIKey: "test-key", Model: DefaultModel, TransportPref: TransportAuto},
		Call:   call,
		LoadPrefs: func(chatID int64) (Prefs, bool, error) {
			p, ok := prefs[chatID]
			return p, ok, nil
		},
		SavePrefs: func(chatID int64, p Prefs) error {
			prefs[chatID] = p
			return nil
		},
		ProviderFactory: func(Prefs, EnvConfig) (VoiceProvider, error) {
			return provider, nil
		},
	})
	return svc, &prefs
}

func TestServiceJoinLeaveMusicArbiter(t *testing.T) {
	call := &fakeCall{musicLoaded: true}
	provider := newFakeProvider("token")
	svc, _ := newTestService(call, provider)
	const chat = int64(-1001)

	status, err := svc.Join(context.Background(), chat)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Running || status.TransportActive != "token" || status.Voice != "Sulafat" {
		t.Fatalf("status after join: %+v", status)
	}
	if status.MusicState != "paused_by_live" {
		t.Fatalf("music_state = %q, want paused_by_live", status.MusicState)
	}
	call.mu.Lock()
	if call.musicPauses != 1 || !call.capture {
		t.Fatalf("pauses=%d capture=%v", call.musicPauses, call.capture)
	}
	call.mu.Unlock()
	if !svc.HoldsOutput(chat) {
		t.Fatal("AI must hold output after join")
	}
	// Idempotent re-join.
	if _, err := svc.Join(context.Background(), chat); err != nil {
		t.Fatal(err)
	}
	// Music bind preempts the AI.
	svc.MusicAcquire(chat)
	if svc.HoldsOutput(chat) {
		t.Fatal("music preempt must take the output")
	}
	if got := svc.Status(chat).MusicState; got != "preempted_ai" {
		t.Fatalf("music_state = %q, want preempted_ai", got)
	}
	// Music stop hands it back.
	svc.MusicRelease(chat)
	if !svc.HoldsOutput(chat) {
		t.Fatal("AI must regain output on music release")
	}
	// Leave resumes music and is idempotent.
	status = svc.Leave(chat)
	if status.Running {
		t.Fatal("still running after leave")
	}
	call.mu.Lock()
	resumes := call.musicResumes
	call.mu.Unlock()
	if resumes < 1 {
		t.Fatal("leave must resume paused music")
	}
	svc.Leave(chat)
}

func TestServiceStatusNeverLeaksSecrets(t *testing.T) {
	call := &fakeCall{}
	provider := newFakeProvider("apikey")
	svc, _ := newTestService(call, provider)
	status, err := svc.Join(context.Background(), -1002)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), "test-key") || strings.Contains(string(raw), "mint.example") {
		t.Fatalf("status leaks credentials: %s", raw)
	}
	svc.Leave(-1002)
}

func TestServicePersonaTransportPersist(t *testing.T) {
	call := &fakeCall{}
	provider := newFakeProvider("token")
	svc, prefs := newTestService(call, provider)
	const chat = int64(-1003)
	idx := 3
	persona, err := svc.Persona(chat, &idx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if persona.TemplateIndex != 3 || persona.Voice != "Puck" || len(persona.Templates) != 30 {
		t.Fatalf("persona status: %+v", persona)
	}
	if persona.Applies != "now" {
		t.Fatalf("applies = %q, want now while idle", persona.Applies)
	}
	selected := 0
	for _, tmpl := range persona.Templates {
		if tmpl.Selected {
			selected++
		}
	}
	if selected != 1 {
		t.Fatalf("selected templates = %d, want 1", selected)
	}
	bad := 31
	if _, err := svc.Persona(chat, &bad, nil); err == nil {
		t.Fatal("template 31 must error")
	}
	if _, err := svc.Transport(chat, "apikey"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Transport(chat, "bogus"); err == nil {
		t.Fatal("bogus transport must error")
	}
	if (*prefs)[chat].TemplateIndex != 3 || (*prefs)[chat].Transport != "apikey" {
		t.Fatalf("prefs not persisted: %+v", (*prefs)[chat])
	}
	// While running, a persona change applies next join.
	if _, err := svc.Join(context.Background(), chat); err != nil {
		t.Fatal(err)
	}
	defer svc.Leave(chat)
	persona, err = svc.Persona(chat, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if persona.Applies != "next_join" {
		t.Fatalf("applies = %q, want next_join while running", persona.Applies)
	}
}

func TestServiceParticipantContext(t *testing.T) {
	call := &fakeCall{}
	provider := newFakeProvider("token")
	svc, _ := newTestService(call, provider)
	const chat = int64(-1004)
	if _, err := svc.Join(context.Background(), chat); err != nil {
		t.Fatal(err)
	}
	defer svc.Leave(chat)
	status := svc.Participant(chat, "joined", Participant{UserID: 7, Name: "Asha", AudioSourceID: 777}, nil)
	if len(status.Participants) != 1 || status.Participants[0] != "Asha" {
		t.Fatalf("participants = %v", status.Participants)
	}
	// Join context injected; speaking flag -> speaker context.
	speaking := true
	status = svc.Participant(chat, "updated", Participant{UserID: 7, Name: "Asha", AudioSourceID: 777}, &speaking)
	if status.Speaker != "Asha" {
		t.Fatalf("speaker = %q", status.Speaker)
	}
	if provider.contextCount() != 2 {
		t.Fatalf("contexts = %d, want join+speaker", provider.contextCount())
	}
	// Inbound frame from her SSRC reaches capture (no panic,
	// speaker already active).
	svc.OnInboundFrame(chat, 777, make([]byte, CallFrameBytes))
}

func TestServiceLossCleansUp(t *testing.T) {
	call := &fakeCall{musicLoaded: true}
	provider := newFakeProvider("token")
	svc, _ := newTestService(call, provider)
	const chat = int64(-1005)
	if _, err := svc.Join(context.Background(), chat); err != nil {
		t.Fatal(err)
	}
	provider.die(errTestLoss)
	waitFor(t, "loss cleanup", func() bool {
		return !svc.Engaged(chat) && svc.Status(chat).LastError != ""
	})
	call.mu.Lock()
	resumes := call.musicResumes
	call.mu.Unlock()
	if resumes < 1 {
		t.Fatal("loss must resume paused music")
	}
}

var errTestLoss = &ProviderError{Msg: "socket gone"}

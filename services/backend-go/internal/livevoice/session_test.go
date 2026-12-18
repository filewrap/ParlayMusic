package livevoice

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeSource struct {
	mu       sync.Mutex
	callback ConsumerCallback
	rate     int
}

func (s *fakeSource) Subscribe(cb ConsumerCallback, rate, channels int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callback = cb
	s.rate = rate
	return 1
}

func (s *fakeSource) Unsubscribe(int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callback = nil
}

func (s *fakeSource) emit(pcm []byte) {
	s.mu.Lock()
	cb := s.callback
	s.mu.Unlock()
	if cb != nil {
		cb(AudioChunk{PCM: pcm, Rate: GeminiInputRate, Channels: 1})
	}
}

type fakeSink struct {
	mu        sync.Mutex
	chunks    []AudioChunk
	flushes   int
	ready     int
	chunkSeen chan struct{}
	once      sync.Once
}

func newFakeSink() *fakeSink { return &fakeSink{chunkSeen: make(chan struct{})} }

func (s *fakeSink) PlayChunk(chunk AudioChunk) {
	s.mu.Lock()
	s.chunks = append(s.chunks, chunk)
	s.mu.Unlock()
	s.once.Do(func() { close(s.chunkSeen) })
}

func (s *fakeSink) Interrupt() {
	s.mu.Lock()
	s.flushes++
	s.mu.Unlock()
}

func (s *fakeSink) MarkReady() {
	s.mu.Lock()
	s.ready++
	s.mu.Unlock()
}

func (s *fakeSink) snapshot() ([]AudioChunk, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AudioChunk(nil), s.chunks...), s.flushes, s.ready
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSessionEngageForwardAndReply(t *testing.T) {
	provider := newFakeProvider("token")
	source := &fakeSource{}
	sink := newFakeSink()
	var mu sync.Mutex
	var starts, ends, speaking int
	mgr := NewProviderSessionManager(provider, source, sink, SessionHooks{
		OnReplyStart: func() { mu.Lock(); starts++; mu.Unlock() },
		OnReplyEnd:   func() { mu.Lock(); ends++; mu.Unlock() },
		OnSpeaking:   func() { mu.Lock(); speaking++; mu.Unlock() },
	})
	if err := mgr.Engage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if source.rate != GeminiInputRate {
		t.Fatalf("subscribed at %d Hz, want %d", source.rate, GeminiInputRate)
	}
	source.emit([]byte{9, 9})
	provider.mu.Lock()
	sent := len(provider.audio)
	provider.mu.Unlock()
	if sent != 1 {
		t.Fatalf("captured chunks forwarded = %d, want 1", sent)
	}
	// Reply turn: gap chunk first, then audio; turn complete
	// marks ready and ends the turn.
	provider.events <- AudioEvent([]byte{5, 5, 5, 5})
	provider.events <- TurnCompleteEvent()
	waitFor(t, "reply end", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return ends == 1
	})
	chunks, _, ready := sink.snapshot()
	if len(chunks) != 2 {
		t.Fatalf("sink chunks = %d, want gap+audio", len(chunks))
	}
	wantGap := msToBytes(GeminiOutputRate, GapMs)
	if len(chunks[0].PCM) != wantGap {
		t.Fatalf("gap chunk = %d bytes, want %d", len(chunks[0].PCM), wantGap)
	}
	if ready != 1 {
		t.Fatalf("mark-ready calls = %d, want 1", ready)
	}
	mu.Lock()
	if starts != 1 || speaking != 1 {
		t.Fatalf("starts=%d speaking=%d, want 1/1", starts, speaking)
	}
	mu.Unlock()
	// Speaker notes: duplicate dropped.
	mgr.NoteSpeaker("Asha")
	mgr.NoteSpeaker("Asha")
	mgr.NoteSpeaker("Ravi")
	if provider.contextCount() != 2 {
		t.Fatalf("speaker contexts = %d, want 2 (dup dropped)", provider.contextCount())
	}
	mgr.Disengage()
	if mgr.Engaged() {
		t.Fatal("still engaged after disengage")
	}
}

func TestSessionInterruptionFlushes(t *testing.T) {
	provider := newFakeProvider("apikey")
	sink := newFakeSink()
	mgr := NewProviderSessionManager(provider, &fakeSource{}, sink, SessionHooks{})
	if err := mgr.Engage(context.Background()); err != nil {
		t.Fatal(err)
	}
	provider.events <- AudioEvent([]byte{1, 2})
	<-sink.chunkSeen
	provider.events <- InterruptedEvent()
	waitFor(t, "interrupt flush", func() bool {
		_, flushes, _ := sink.snapshot()
		return flushes >= 1
	})
	mgr.Disengage()
}

func TestSessionLossDisengagesAndReports(t *testing.T) {
	provider := newFakeProvider("token")
	loss := make(chan string, 1)
	mgr := NewProviderSessionManager(provider, &fakeSource{}, newFakeSink(), SessionHooks{
		OnLoss: func(reason string) { loss <- reason },
	})
	if err := mgr.Engage(context.Background()); err != nil {
		t.Fatal(err)
	}
	provider.die(errors.New("socket gone"))
	select {
	case reason := <-loss:
		if reason == "" {
			t.Fatal("empty loss reason")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loss handler not called")
	}
	if mgr.Engaged() {
		t.Fatal("pipeline must disengage on loss")
	}
}

func TestSessionEngageOpenFailure(t *testing.T) {
	provider := newFakeProvider("token")
	provider.openErr = quotaErr()
	mgr := NewProviderSessionManager(provider, &fakeSource{}, newFakeSink(), SessionHooks{})
	err := mgr.Engage(context.Background())
	if err == nil || !IsQuota(err) {
		t.Fatalf("engage err = %v, want quota", err)
	}
	if mgr.Engaged() {
		t.Fatal("failed engage must stay disengaged")
	}
}

func TestSpeakerTracker(t *testing.T) {
	var speakers []string
	var joins []string
	tracker := NewSpeakerTracker(
		func(_ int64, name string) { speakers = append(speakers, name) },
		func(action string, p Participant) { joins = append(joins, action+":"+p.Name) },
	)
	tracker.ParticipantUpdate("joined", Participant{UserID: 1, Name: "Asha", AudioSourceID: 111})
	tracker.ParticipantUpdate("updated", Participant{UserID: 1, Name: "Asha", AudioSourceID: 111})
	tracker.ParticipantUpdate("joined", Participant{UserID: 2, Name: "Ravi", AudioSourceID: 222})
	if len(joins) != 2 {
		t.Fatalf("join notices = %v, want 2 (updated is not a join)", joins)
	}
	tracker.NoteFrameSSRC(111)
	tracker.NoteFrameSSRC(111) // same speaker: no repeat
	tracker.NoteFrameSSRC(999) // unknown SSRC: ignored
	tracker.NoteFrameSSRC(222)
	if len(speakers) != 2 || speakers[0] != "Asha" || speakers[1] != "Ravi" {
		t.Fatalf("speakers = %v", speakers)
	}
	if tracker.ActiveSpeaker() != "Ravi" {
		t.Fatalf("active = %q", tracker.ActiveSpeaker())
	}
	// is_speaking signal switches back.
	speaking := true
	_ = speaking
	tracker.NoteSpeaking(1, true)
	if tracker.ActiveSpeaker() != "Asha" {
		t.Fatalf("active after is_speaking = %q", tracker.ActiveSpeaker())
	}
	tracker.ParticipantUpdate("left", Participant{UserID: 1, Name: "Asha"})
	if tracker.ActiveSpeaker() != "" {
		t.Fatalf("active after leave = %q, want empty", tracker.ActiveSpeaker())
	}
	if len(tracker.ParticipantNames()) != 1 {
		t.Fatalf("roster = %v", tracker.ParticipantNames())
	}
}

func TestCaptureFanOut(t *testing.T) {
	capture := NewAudioCaptureService(400)
	got := make(chan AudioChunk, 4)
	token := capture.Registry().Subscribe(func(chunk AudioChunk) { got <- chunk }, 16000, 1)
	capture.Start()
	defer capture.Stop()
	capture.OnRecordedData(make([]byte, CallFrameBytes))
	select {
	case chunk := <-got:
		if chunk.Rate != 16000 || len(chunk.PCM) != 320 {
			t.Fatalf("chunk = %d Hz %d bytes", chunk.Rate, len(chunk.PCM))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumer got nothing")
	}
	capture.Registry().Unsubscribe(token)
	if capture.Registry().Len() != 0 {
		t.Fatal("unsubscribe failed")
	}
}

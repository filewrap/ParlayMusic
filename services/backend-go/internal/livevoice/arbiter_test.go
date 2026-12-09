package livevoice

import "testing"

type fakeProducer struct {
	name    string
	pauses  int
	resumes int
	onPause func()
}

func (p *fakeProducer) Name() string { return p.name }
func (p *fakeProducer) Pause() error {
	p.pauses++
	if p.onPause != nil {
		p.onPause()
	}
	return nil
}
func (p *fakeProducer) Resume() error { p.resumes++; return nil }

type fakeTarget struct {
	chunks   int
	flushes  int
	ready    int
	lastByte byte
}

func (t *fakeTarget) PlayChunk(chunk AudioChunk) {
	t.chunks++
	if len(chunk.PCM) > 0 {
		t.lastByte = chunk.PCM[0]
	}
}
func (t *fakeTarget) PlayFrame(frame Pcm48kFrame) { t.PlayChunk(frame.AsChunk()) }
func (t *fakeTarget) MarkReady()                  { t.ready++ }
func (t *fakeTarget) Interrupt()                  { t.flushes++ }

func TestArbiterPreemptAndResume(t *testing.T) {
	target := &fakeTarget{}
	arbiter := NewArbiter(target)
	music := &fakeProducer{name: "music"}
	ai := &fakeProducer{name: "ai"}

	if err := arbiter.Acquire(music); err != nil {
		t.Fatal(err)
	}
	// AI engage preempts music: paused + remembered, flushed.
	if err := arbiter.Acquire(ai); err != nil {
		t.Fatal(err)
	}
	if music.pauses != 1 {
		t.Fatalf("music pauses = %d, want 1", music.pauses)
	}
	if arbiter.Holder() != AudioProducer(ai) || arbiter.PausedProducer() != AudioProducer(music) {
		t.Fatal("holder/paused wrong after preempt")
	}
	// Non-holder audio is dropped; holder audio passes.
	arbiter.PlayChunk(music, AudioChunk{PCM: []byte{1}})
	arbiter.PlayChunk(ai, AudioChunk{PCM: []byte{2}})
	if target.chunks != 1 || target.lastByte != 2 {
		t.Fatalf("gate wrong: chunks=%d last=%d", target.chunks, target.lastByte)
	}
	// Release resumes music.
	if err := arbiter.Release(ai); err != nil {
		t.Fatal(err)
	}
	if music.resumes != 1 || arbiter.Holder() != AudioProducer(music) {
		t.Fatal("music must resume on AI release")
	}
	// Release by a non-holder is a no-op.
	if err := arbiter.Release(ai); err != nil {
		t.Fatal(err)
	}
	if arbiter.Holder() != AudioProducer(music) {
		t.Fatal("non-holder release changed the holder")
	}
	// Music release with nothing paused goes idle.
	if err := arbiter.Release(music); err != nil {
		t.Fatal(err)
	}
	if arbiter.Holder() != nil {
		t.Fatal("holder must be nil when idle")
	}
}

func TestArbiterPauseHookFlushNoDeadlock(t *testing.T) {
	// Regression: the AI producer's Pause flushes through its
	// PlaybackHandle (arbiter gate). Acquire must not hold the
	// gate lock across the Pause hook.
	target := &fakeTarget{}
	arbiter := NewArbiter(target)
	ai := &fakeProducer{name: "ai"}
	handle := arbiter.HandleFor(ai)
	ai.onPause = func() { handle.Interrupt() }
	music := &fakeProducer{name: "music"}
	if err := arbiter.Acquire(ai); err != nil {
		t.Fatal(err)
	}
	if err := arbiter.Acquire(music); err != nil {
		t.Fatal(err)
	}
	if ai.pauses != 1 {
		t.Fatalf("ai pauses = %d, want 1", ai.pauses)
	}
}

func TestArbiterForget(t *testing.T) {
	target := &fakeTarget{}
	arbiter := NewArbiter(target)
	ai := &fakeProducer{name: "ai"}
	music := &fakeProducer{name: "music"}
	_ = arbiter.Acquire(ai)
	_ = arbiter.Acquire(music) // ai paused behind music
	arbiter.Forget(ai)         // ai session died while preempted
	if arbiter.PausedProducer() != nil {
		t.Fatal("forget must clear the paused slot")
	}
	if err := arbiter.Release(music); err != nil {
		t.Fatal(err)
	}
	if arbiter.Holder() != nil || ai.resumes != 0 {
		t.Fatal("dead producer must not be resumed")
	}
}

func TestTemplatesRegistry(t *testing.T) {
	if TemplateCount() != 30 {
		t.Fatalf("templates = %d, want 30", TemplateCount())
	}
	def, err := GetTemplate(DefaultTemplateIndex)
	if err != nil {
		t.Fatal(err)
	}
	if def.Voice != "Sulafat" {
		t.Fatalf("default voice = %q, want Sulafat", def.Voice)
	}
	if _, err := GetTemplate(0); err == nil {
		t.Fatal("index 0 must error (1-based)")
	}
	if _, err := GetTemplate(31); err == nil {
		t.Fatal("index 31 must error")
	}
	idx, ok := FindTemplate("sulafat")
	if !ok || idx != 1 {
		t.Fatalf("FindTemplate(sulafat) = %d %v", idx, ok)
	}
	// Every template carries the shared persona + Hindi rule.
	for i := 1; i <= TemplateCount(); i++ {
		tmpl, err := GetTemplate(i)
		if err != nil {
			t.Fatal(err)
		}
		if tmpl.Voice == "" || tmpl.Label == "" {
			t.Fatalf("template %d incomplete: %+v", i, tmpl)
		}
		inst := tmpl.SystemInstruction()
		if len(inst) <= len(HindiRule) || inst[len(inst)-len(HindiRule):] != HindiRule {
			t.Fatalf("template %d system instruction missing Hindi rule suffix", i)
		}
	}
	if DescribeTemplates() == "" {
		t.Fatal("DescribeTemplates empty")
	}
}

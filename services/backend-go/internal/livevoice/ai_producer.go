package livevoice

import (
	"context"
	"log"
)

// AI Voice Pipeline as an Audio Producer behind the Audio
// Output Arbiter (voice/ai_producer.py).
//
// The AI pipeline drives the call output through the Arbiter
// rather than the Playback Sink directly. AiVoiceProducer
// acquires the output when engaged and releases it when
// disengaged; the ProviderSessionManager receives an
// Arbiter-backed sink handle so its reply audio is gated by the
// Arbiter.
//
// Pause/resume implement the producer contract the Arbiter
// calls on handover: pausing drops any half-played reply so the
// preempting producer's audio does not mix; resuming is a no-op
// because the provider stream simply continues once the AI
// regains the output.

// AiVoiceProducer owns the AI pipeline and its hold on the call
// output.
type AiVoiceProducer struct {
	arbiter  *Arbiter
	sink     *PlaybackHandle
	pipeline *ProviderSessionManager
}

// NewAiVoiceProducer wires provider+source through the arbiter.
func NewAiVoiceProducer(provider VoiceProvider, source CapturedSource, arbiter *Arbiter, hooks SessionHooks) *AiVoiceProducer {
	p := &AiVoiceProducer{arbiter: arbiter}
	p.sink = arbiter.HandleFor(p)
	p.pipeline = NewProviderSessionManager(provider, source, p.sink, hooks)
	return p
}

// Name identifies the producer to the arbiter.
func (p *AiVoiceProducer) Name() string { return "ai" }

// Engaged reports whether the pipeline is engaged.
func (p *AiVoiceProducer) Engaged() bool { return p.pipeline.Engaged() }

// Speaking reports whether a reply turn is emitting.
func (p *AiVoiceProducer) Speaking() bool { return p.pipeline.Speaking() }

// NoteSpeaker forwards the current speaker's name to the
// provider as context.
func (p *AiVoiceProducer) NoteSpeaker(name string) {
	p.pipeline.NoteSpeaker(name)
}

// NoteContext forwards arbitrary context (e.g. roster changes)
// to the provider.
func (p *AiVoiceProducer) NoteContext(text string) {
	p.pipeline.NoteContext(text)
}

// Engage takes the call output and opens the provider session.
func (p *AiVoiceProducer) Engage(ctx context.Context) error {
	if err := p.arbiter.Acquire(p); err != nil {
		return err
	}
	if err := p.pipeline.Engage(ctx); err != nil {
		// Do not keep holding the output if the session cannot
		// open.
		_ = p.arbiter.Release(p)
		return err
	}
	return nil
}

// Disengage closes the provider session and releases the call
// output.
func (p *AiVoiceProducer) Disengage() {
	p.pipeline.Disengage()
	_ = p.arbiter.Release(p)
}

// Pause drops pending reply audio so a preempting producer does
// not mix. (Arbiter producer contract.)
func (p *AiVoiceProducer) Pause() error {
	p.sink.Interrupt()
	return nil
}

// Resume is a no-op: the provider stream continues once the AI
// regains output. (Arbiter producer contract.)
func (p *AiVoiceProducer) Resume() error {
	log.Printf("livevoice: AI voice producer resumed")
	return nil
}

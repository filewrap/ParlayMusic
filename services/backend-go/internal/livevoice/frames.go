// Package livevoice is the Gemini Live voice pipeline ported whole
// from Parlay (Python) voice/ + audio/ (unification step 3,
// DESIGN-UNIFY §2.4/§6/§8.3). Port map:
//
//	voice/provider.py        -> provider.go
//	voice/gemini_ws.py       -> gemini_ws.go (live-token transport)
//	voice/gemini.py          -> gemini_ws.go (API-key transport; the
//	                            google-genai SDK leg is replaced by
//	                            the same BidiGenerateContent wire
//	                            protocol over a raw WebSocket, so
//	                            speaker context works on both legs —
//	                            Parlay's SDK leg had no send_context)
//	voice/live_token.py      -> live_token.go (mint-response model
//	                            now respected — Parlay ignored it)
//	voice/fallback.py        -> fallback.go (+ quota-failure
//	                            auto-retry on the other transport)
//	voice/session_manager.py -> session_manager.go
//	voice/ai_producer.py     -> ai_producer.go
//	voice/templates.py       -> templates.go (30 voice templates)
//	audio/frames.py          -> frames.go
//	audio/buffers.py         -> buffers.go (capture queue + jitter)
//	audio/resampler.py       -> resampler.go (pure Go, same math)
//	audio/capture.py         -> capture.go
//	audio/playback.py        -> playback.go
//	audio/arbiter.py         -> arbiter.go
//	audio/bridge.py          -> bridge.go
//	audio/rawcall.py         -> bridge.go + speaker.go over the
//	                            ntgcalls cgo surface in
//	                            internal/voice (frames callback =
//	                            capture side, external-frame push =
//	                            playout, SSRC speaker detection)
//
// The per-chat session service (service.go) is the app.py/runtime.py
// wiring: engage/disengage, arbiter vs the music feed, participant
// roster + speaker context, persisted persona/transport picks.
package livevoice

// Call-boundary format (audio/frames.py): ntgcalls raw path is
// 16-bit little-endian PCM at 48 kHz, stereo, in 10 ms frames
// (480 samples/channel -> 960 samples -> 1920 bytes). Consumers
// (Gemini) work at other rates and mono, so audio handed across
// the bridge is always rate- and channel-tagged.
const (
	CallRate     = 48000
	CallChannels = 2
	FrameMs      = 10
	SampleWidth  = 2 // bytes per sample (S16LE)

	// CallFrameBytes is one 10 ms stereo frame at 48 kHz:
	// 480 * 2ch * 2 bytes = 1920.
	CallFrameBytes = (CallRate * FrameMs / 1000) * CallChannels * SampleWidth
)

// BytesPerMs is the byte count of one millisecond of S16LE PCM at
// the given rate/channels.
func BytesPerMs(rate, channels int) int {
	return rate * channels * SampleWidth / 1000
}

// AudioChunk is rate- and channel-tagged S16LE PCM handed to/from
// consumers.
type AudioChunk struct {
	PCM      []byte
	Rate     int
	Channels int
}

// DurationMs is the chunk's playout duration in milliseconds.
func (c AudioChunk) DurationMs() float64 {
	denom := BytesPerMs(c.Rate, c.Channels)
	if denom == 0 {
		return 0
	}
	return float64(len(c.PCM)) / float64(denom)
}

// Pcm48kFrame is one unit of S16LE PCM at the 48 kHz stereo call
// boundary. Not necessarily exactly 10 ms: overflow/short frames
// are tolerated and handled by consumers rather than rejected.
type Pcm48kFrame struct {
	PCM []byte
}

// DurationMs is the frame's playout duration in milliseconds.
func (f Pcm48kFrame) DurationMs() float64 {
	return float64(len(f.PCM)) / float64(BytesPerMs(CallRate, CallChannels))
}

// AsChunk tags the frame at the call boundary format.
func (f Pcm48kFrame) AsChunk() AudioChunk {
	return AudioChunk{PCM: f.PCM, Rate: CallRate, Channels: CallChannels}
}

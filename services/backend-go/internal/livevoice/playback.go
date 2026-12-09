package livevoice

// Playback (audio/playback.py): outbound handling backed by a
// bounded jitter buffer.
//
// The outbound pump pulls exactly the requested byte count every
// 10 ms cycle and pushes it to ntgcalls; it reads only from the
// PlaybackBuffer (no blocking work), substituting silence when
// empty. Producers (AI pipeline, file playback) enqueue provider
// audio, which is up-converted to 48 kHz stereo before entering
// the buffer. The buffer holds a short cushion before draining a
// run of audio and re-fills the cushion on an underrun, so
// bursty provider audio plays smoothly instead of shattering.
// MarkReady releases a run shorter than the cushion at its turn
// boundary.

const (
	// DefaultPrebufferMs is the cushion held before a run of
	// audio begins draining. Enough to absorb the burstiness of
	// native-audio replies without adding much latency.
	DefaultPrebufferMs = 200
	// DefaultMaxMs is the high safety ceiling: audio is only
	// discarded past this, so ordinary jitter never drops. Far
	// above the cushion so it does not interfere with pacing.
	DefaultMaxMs = 6000
)

// PlaybackService owns the playback buffer.
type PlaybackService struct {
	resampler Resampler
	buffer    *PlaybackBuffer
}

// NewPlaybackService builds a playback service with the Parlay
// defaults (6000 ms ceiling, drop-oldest, 200 ms cushion).
func NewPlaybackService() *PlaybackService {
	return &PlaybackService{
		buffer: NewPlaybackBuffer(DefaultMaxMs, OverflowDropOldest, DefaultPrebufferMs),
	}
}

// OnPlayedData returns exactly length bytes, padding with
// silence when the buffer is short or still priming. No blocking
// work.
func (s *PlaybackService) OnPlayedData(length int) []byte {
	return s.buffer.Take(length)
}

// EnqueueChunk enqueues provider audio, up-converting to the
// 48 kHz call format.
func (s *PlaybackService) EnqueueChunk(chunk AudioChunk) {
	frame := s.resampler.ToCall(chunk)
	if len(frame.PCM) > 0 {
		s.buffer.Enqueue(frame)
	}
}

// EnqueueFrame enqueues audio already at the 48 kHz call format.
func (s *PlaybackService) EnqueueFrame(frame Pcm48kFrame) {
	if len(frame.PCM) > 0 {
		s.buffer.Enqueue(frame)
	}
}

// MarkReady releases buffered audio now even if the cushion is
// not yet full.
func (s *PlaybackService) MarkReady() { s.buffer.MarkReady() }

// Flush clears pending audio at once (used on interruption).
func (s *PlaybackService) Flush() { s.buffer.Flush() }

// Clear releases buffered audio when the session ends.
func (s *PlaybackService) Clear() { s.buffer.Flush() }

// QueuedBytes is the buffered byte count.
func (s *PlaybackService) QueuedBytes() int { return s.buffer.Len() }

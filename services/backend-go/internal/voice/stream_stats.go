package voice

import (
	"context"
	"io"
	"os"
	"time"
)

type durationKey struct{}

func WithSourceDuration(ctx context.Context, sec int64) context.Context {
	return context.WithValue(ctx, durationKey{}, sec)
}

type readSeekCloser interface {
	io.ReadSeeker
	io.Closer
}
type sizedReader struct {
	readSeekCloser
	size int64
}

func sourceAverage(r io.Reader, ctx context.Context) int64 {
	if pre, ok := r.(interface{ SourceAverageBPS() int64 }); ok {
		return pre.SourceAverageBPS()
	}
	duration, _ := ctx.Value(durationKey{}).(int64)
	if duration <= 0 {
		return 0
	}
	var size int64
	switch src := r.(type) {
	case *sizedReader:
		size = src.size
	case *os.File:
		if s, err := src.Stat(); err == nil && s.Mode().IsRegular() {
			size = s.Size()
		}
	case *progressiveAudioFile:
		src.mu.Lock()
		if src.done && src.dlErr == nil {
			size = src.downloaded
		}
		src.mu.Unlock()
	}
	if size <= 0 || size > (1<<63-1)/8 {
		return 0
	}
	return size * 8 / duration
}

// StreamTelemetry deliberately has no packet count: SendFrame consumes raw PCM;
// the ntgcalls ABI has no encoded RTP byte counter. Unknown rates remain null/absent.
type StreamTelemetry struct {
	Active           bool     `json:"active"`
	State            string   `json:"state"`
	Paused           bool     `json:"paused"`
	Frames           int64    `json:"frames"`
	PCMBytes         int64    `json:"pcm_bytes"`
	PCMBytesPerSec   *float64 `json:"pcm_bytes_per_sec"`
	SourceAverageBPS int64    `json:"source_average_bps,omitempty"`
	OpusTargetBPS    int32    `json:"opus_target_bps,omitempty"`
	TelegramWireBPS  *int64   `json:"telegram_wire_bps"`
}

func (m *Manager) StreamStats(chatID int64) StreamTelemetry {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[chatID]
	if c == nil {
		return StreamTelemetry{State: "idle"}
	}
	s := StreamTelemetry{State: c.State.String(), Paused: c.Paused, Active: true}
	if c.FeedEnded {
		if c.FeedErr != nil {
			s.State = "failed"
		} else {
			s.State = "ended"
		}
	}
	if f := c.feed; f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		s.Frames, s.PCMBytes, s.SourceAverageBPS = f.framesSent, f.bytesSent, f.sourceAvgBPS
		if f.sampleRate > 0 || (!f.lastFrameAt.IsZero() && time.Since(f.lastFrameAt) >= 2*time.Second) {
			rate := f.sampleRate
			if c.Paused || c.FeedEnded || time.Since(f.lastFrameAt) >= 2*time.Second {
				rate = 0
			}
			s.PCMBytesPerSec = &rate
		}
	}
	return s
}

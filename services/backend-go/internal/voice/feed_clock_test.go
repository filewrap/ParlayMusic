package voice

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"parlay/backend-go/internal/dsp"
)

type clockStream struct{}

func (s *clockStream) ReadFrame() ([]byte, bool, error)          { return []byte{1}, false, nil }
func (s *clockStream) LoadNext(io.ReadCloser, dsp.Options) error { return nil }
func (s *clockStream) SetParams(dsp.Options) error               { return nil }
func (s *clockStream) Close() error                              { return nil }

type clockSink struct{ sent atomic.Int64 }

func (s *clockSink) SendFrame(_ int64, _ []byte) error {
	s.sent.Add(1)
	return nil
}

func TestDSPFeedRoomLifetimeAndResumeCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req, cancel := context.WithCancel(t.Context())
		s := new(clockSink)
		f, err := startDSPFeed(req, s, 1, new(clockStream), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Stop()
		synctest.Wait()
		cancel()
		time.Sleep(3 * FrameDuration)
		synctest.Wait()
		if s.sent.Load() < 3 {
			t.Fatal("request cancellation terminated playback")
		}
		f.Pause()
		synctest.Wait()
		before := s.sent.Load()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if s.sent.Load() != before {
			t.Fatal("frames sent while paused")
		}
		f.Resume()
		synctest.Wait()
		if s.sent.Load() != before+1 {
			t.Fatalf("resume burst: got %d immediate frames", s.sent.Load()-before)
		}
		time.Sleep(5 * FrameDuration)
		synctest.Wait()
		if s.sent.Load() != before+6 {
			t.Fatalf("wrong cadence after resume: %d", s.sent.Load()-before)
		}
	})
}

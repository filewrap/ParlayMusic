package voice

import (
	"context"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestStreamStatsBoundSource(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "sample")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Truncate(480000); err != nil {
		t.Fatal(err)
	}
	if x := sourceAverage(f, WithSourceDuration(t.Context(), 30)); x != 128000 {
		t.Fatalf("source average = %d", x)
	}
	if x := sourceAverage(f, context.Background()); x != 0 {
		t.Fatalf("unknown duration invented %d", x)
	}
	pf := &progressiveAudioFile{downloaded: 480000}
	if x := sourceAverage(pf, WithSourceDuration(t.Context(), 30)); x != 0 {
		t.Fatalf("partial download = %d", x)
	}
}

func TestStreamStatsMultipleViewersAndLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, err := startDSPFeed(t.Context(), new(clockSink), 1, new(clockStream), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Stop()
		m := &Manager{calls: map[int64]*Call{1: {State: StateConnected, feed: f}}}
		synctest.Wait()
		if st := m.StreamStats(9); st.State != "idle" || st.Active {
			t.Fatalf("unexpected idle stats: %+v", st)
		}
		if st := m.StreamStats(1); st.PCMBytesPerSec != nil {
			t.Fatal("invented first-sample throughput")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		a, b := m.StreamStats(1), m.StreamStats(1)
		if a.Frames < 100 || a.PCMBytesPerSec == nil || b.PCMBytesPerSec == nil || *a.PCMBytesPerSec != 100 || *b.PCMBytesPerSec != 100 || a.TelegramWireBPS != nil {
			t.Fatalf("bad throughput: %+v %+v", a, b)
		}
		f.mu.Lock()
		f.sourceAvgBPS = 128000
		f.mu.Unlock()
		f.fireTransition()
		if m.StreamStats(1).SourceAverageBPS != 0 {
			t.Fatal("previous source leaked on gapless promotion")
		}
		m.calls[1].Paused = true
		f.Pause()
		if st := m.StreamStats(1); !st.Paused || st.PCMBytesPerSec == nil || *st.PCMBytesPerSec != 0 {
			t.Fatalf("bad paused stats: %+v", st)
		}
		m.calls[1].FeedEnded = true
		if m.StreamStats(1).State != "ended" {
			t.Fatal("ended feed still shown active")
		}
	})
}

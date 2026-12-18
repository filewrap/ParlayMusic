package room

import (
	"context"
	"errors"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
)

// Skip during loop must pop, not replay (deep audit B Q2): vc.skip
// reaches Advance directly with fromSkip=true.
func TestSkipDuringLoopPops(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	_ = m.Enqueue(1, mkTrack("yt:b", 100), 7)
	if _, err := m.SetLoop(1, 3); err != nil {
		t.Fatalf("SetLoop: %v", err)
	}
	out, err := m.Advance(context.Background(), 1, "", true)
	if err != nil || out.Kind != AdvanceNext || out.Track == nil || out.Track.ID != "yt:b" {
		t.Fatalf("skip during loop: %+v %v", out, err)
	}
	snap, _ := m.Snapshot(1)
	if snap.Loop != 0 {
		t.Fatalf("loop not reset by skip: %d", snap.Loop)
	}
}

// RestorePlaying must not double-count the position.
func TestRestorePlayingPosition(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 300))
	if err := m.RestorePlaying(1, mkTrack("yt:a", 300), 42, 120); err != nil {
		t.Fatalf("RestorePlaying: %v", err)
	}
	snap, _ := m.Snapshot(1)
	if snap.PositionSec < 120 || snap.PositionSec > 121 {
		t.Fatalf("restored position = %d, want ~120 (not 240)", snap.PositionSec)
	}
	if snap.RequestedBy != 42 {
		t.Fatalf("restored requested_by = %d, want 42", snap.RequestedBy)
	}
}

// A speed change must not retroactively rescale elapsed time.
func TestSetSpeedRebasesClock(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 600))
	rs := m.rooms[1]
	rs.st.PositionSec = 0
	rs.startedAt = time.Now().Add(-60 * time.Second) // 60s at 1x
	snap, err := m.SetSpeed(1, 2.0)
	if err != nil {
		t.Fatalf("SetSpeed: %v", err)
	}
	if snap.PositionSec < 59 || snap.PositionSec > 62 {
		t.Fatalf("position after 1x->2x = %d, want ~60 (not 120)", snap.PositionSec)
	}
}

// Stop->play->stop during an autoplay pick: the stale pick must
// not resurrect playback (generation guard).
func TestAutoplayStalePickAfterStopPlayStop(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	m.SetPicker(func(_ context.Context, _ PickRequest) (model.Track, error) {
		_, _ = m.Stop(1)
		_, _ = m.Play(1, mkTrack("yt:x", 100), 7)
		_, _ = m.Stop(1)
		return mkTrack("yt:pick", 100), nil
	})
	out, err := m.Advance(context.Background(), 1, "yt:a", false)
	if err != nil || out.Kind != AdvanceNoOp {
		t.Fatalf("stale pick advance: %+v %v", out, err)
	}
	snap, _ := m.Snapshot(1)
	if snap.Track != nil {
		t.Fatalf("stale pick resurrected playback: %+v", snap.Track)
	}
}

// Duplicate admission: playing or waiting duplicates are rejected.
func TestDuplicateAdmission(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	if _, err := m.Play(1, mkTrack("yt:a", 100), 7); !errors.Is(err, ErrDuplicateTrack) {
		t.Fatalf("play duplicate of playing: %v", err)
	}
	_ = m.Enqueue(1, mkTrack("yt:b", 100), 7)
	if err := m.Enqueue(1, mkTrack("yt:b", 100), 7); !errors.Is(err, ErrDuplicateTrack) {
		t.Fatalf("enqueue duplicate of waiting: %v", err)
	}
	// Queued-only room: playing a waiting track is a duplicate too.
	_ = m.Enqueue(2, mkTrack("yt:c", 100), 7)
	if _, err := m.Play(2, mkTrack("yt:c", 100), 7); !errors.Is(err, ErrDuplicateTrack) {
		t.Fatalf("play duplicate of queued-only: %v", err)
	}
}

// Seek end guard: forward seek inside the last 10s is refused;
// backward seek there still works; RestorePosition bypasses.
func TestSeekEndGuard(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	if _, err := m.RestorePosition(1, 95); err != nil {
		t.Fatalf("RestorePosition: %v", err)
	}
	if _, err := m.SeekTo(1, 99); !errors.Is(err, ErrInvalid) {
		t.Fatalf("forward seek at 95/100: %v, want refusal", err)
	}
	snap, err := m.SeekTo(1, 10)
	if err != nil || snap.PositionSec != 10 {
		t.Fatalf("backward seek: %+v %v", snap, err)
	}
}

// Queue move is atomic and waiting-only.
func TestQueueMove(t *testing.T) {
	m := newTestManager(t)
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	for _, id := range []string{"yt:b", "yt:c", "yt:d"} {
		_ = m.Enqueue(1, mkTrack(id, 100), 7)
	}
	q, err := m.Move(1, 2, 0)
	if err != nil || len(q) != 3 || q[0].Track.ID != "yt:d" || q[1].Track.ID != "yt:b" {
		t.Fatalf("Move 2->0: %+v %v", q, err)
	}
	if _, err := m.Move(1, 0, 9); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Move out of range: %v", err)
	}
	q, _ = m.Queue(1)
	if q[0].Track.ID != "yt:d" {
		t.Fatalf("failed move mutated queue: %+v", q)
	}
}

// Previous walks back; displaced track waits next.
func TestPreviousTrack(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	_ = m.Enqueue(1, mkTrack("yt:b", 100), 7)
	_ = m.Enqueue(1, mkTrack("yt:c", 100), 7)
	if _, err := m.Advance(ctx, 1, "yt:a", false); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	snap, _ := m.Snapshot(1)
	if snap.PreviousTrackID != "yt:a" {
		t.Fatalf("previous_track_id = %q, want yt:a", snap.PreviousTrackID)
	}
	snap, prev, err := m.Previous(1)
	if err != nil || prev.ID != "yt:a" || snap.Track == nil || snap.Track.ID != "yt:a" {
		t.Fatalf("Previous: %+v %v %v", snap, prev, err)
	}
	if len(snap.Queue) != 2 || snap.Queue[0].Track.ID != "yt:b" || snap.Queue[1].Track.ID != "yt:c" {
		t.Fatalf("queue after previous: %+v", snap.Queue)
	}
	// No earlier track left.
	if _, _, err := m.Previous(1); !errors.Is(err, ErrNoPrevious) {
		t.Fatalf("Previous with empty history: %v", err)
	}
	// Previous after stop restarts the last played track.
	if _, err := m.Stop(1); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	snap, prev, err = m.Previous(1)
	if err != nil || prev.ID != "yt:a" || snap.Track == nil {
		t.Fatalf("Previous after stop: %+v %v %v", snap, prev, err)
	}
}

func TestForcePlayPreservesPending(t *testing.T) {
	m := newTestManager(t)
	_, _ = m.Play(1, model.Track{ID: "a", Title: "A"}, 1)
	_, _ = m.Play(1, model.Track{ID: "b", Title: "B"}, 1)
	_, _ = m.Play(1, model.Track{ID: "c", Title: "C"}, 1)
	out, err := m.ForcePlay(1, model.Track{ID: "d", Title: "D"}, 2)
	if err != nil || !out.Started { t.Fatalf("force %v %+v", err, out) }
	snap, _ := m.Snapshot(1)
	if snap.Track == nil || snap.Track.ID != "d" { t.Fatalf("current %+v", snap.Track) }
	if len(snap.Queue) != 2 || snap.Queue[0].Track.ID != "b" || snap.Queue[1].Track.ID != "c" {
		t.Fatalf("pending lost %+v", snap.Queue)
	}
	m.ReplaceCurrent(1, model.Track{ID: "yt:d", Title: "D", Source: "youtube"})
	snap, _ = m.Snapshot(1)
	if snap.Track.Source != "youtube" || len(snap.Queue) != 2 { t.Fatalf("replace %+v", snap) }
}

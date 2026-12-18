package room

import (
	"context"
	"testing"
)

// Loop-queue mode (openradiobot /loop queue, audit 2026-12-13
// item 25): the ended track re-queues at the end.
func TestLoopQueueRequeuesEndedTrack(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	_ = m.Enqueue(1, mkTrack("yt:b", 100), 7)
	_ = m.Enqueue(1, mkTrack("yt:c", 100), 7)
	snap, err := m.SetLoopQueue(1, true)
	if err != nil || !snap.LoopQueue {
		t.Fatalf("SetLoopQueue: %+v %v", snap, err)
	}
	// a ends -> b plays, a is back at the end: queue [c, a].
	out, err := m.Advance(ctx, 1, "yt:a", false)
	if err != nil || out.Kind != AdvanceNext || out.Track == nil || out.Track.ID != "yt:b" {
		t.Fatalf("Advance a: %+v %v", out, err)
	}
	snap, _ = m.Snapshot(1)
	if len(snap.Queue) != 2 || snap.Queue[0].Track.ID != "yt:c" || snap.Queue[1].Track.ID != "yt:a" {
		t.Fatalf("queue after a ended: %+v", snap.Queue)
	}
	// Full rotation returns to a; the room never drains.
	for _, ended := range []string{"yt:b", "yt:c"} {
		if _, err := m.Advance(ctx, 1, ended, false); err != nil {
			t.Fatalf("Advance %s: %v", ended, err)
		}
	}
	snap, _ = m.Snapshot(1)
	if snap.Track == nil || snap.Track.ID != "yt:a" || len(snap.Queue) != 2 {
		t.Fatalf("after full rotation: %+v", snap)
	}
	// Skip also re-queues (source behaviour): a skipped, b plays,
	// a waits at the end.
	out, err = m.Skip(ctx, 1)
	if err != nil || out.Track == nil || out.Track.ID != "yt:b" {
		t.Fatalf("Skip: %+v %v", out, err)
	}
	snap, _ = m.Snapshot(1)
	if len(snap.Queue) != 2 || snap.Queue[1].Track.ID != "yt:a" {
		t.Fatalf("queue after skip: %+v", snap.Queue)
	}
	// Turning it off drains normally again.
	if _, err := m.SetLoopQueue(1, false); err != nil {
		t.Fatalf("SetLoopQueue off: %v", err)
	}
	for _, ended := range []string{"yt:b", "yt:c", "yt:a"} {
		out, err = m.Advance(ctx, 1, ended, false)
		if err != nil {
			t.Fatalf("Advance %s after off: %v", ended, err)
		}
	}
	if out.Kind != AdvanceIdle {
		t.Fatalf("drained advance: %+v, want idle", out)
	}
}

func TestLoopQueueSingleTrackReplays(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	mustPlay(t, m, 1, mkTrack("yt:a", 100))
	if _, err := m.SetLoopQueue(1, true); err != nil {
		t.Fatalf("SetLoopQueue: %v", err)
	}
	out, err := m.Advance(ctx, 1, "yt:a", false)
	if err != nil || out.Kind != AdvanceNext || out.Track == nil || out.Track.ID != "yt:a" {
		t.Fatalf("single-track loop-queue advance: %+v %v", out, err)
	}
}

func TestSetLoopQueueIdleErrors(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.SetLoopQueue(99, true); err == nil {
		t.Fatal("SetLoopQueue on missing room must error")
	}
}

package handlers

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/room"
)

func apTrack(id, title string, dur int64) model.Track {
	return model.Track{ID: id, Title: title, Source: "jiosaavn",
		DurationSec: dur, StreamURL: "https://example.invalid/" + id}
}

func TestBadSongAndDurationFilters(t *testing.T) {
	req := room.PickRequest{Last: apTrack("seed", "Seed Song", 200),
		Exclude: map[string]bool{"seed": true}}
	bad := []model.Track{
		apTrack("1", "Hindi Songs Jukebox 2024", 300),
		apTrack("2", "Best Of Arijit Singh", 300),
		apTrack("3", "Song (Live)", 300),
		apTrack("4", "Short Clip", 45),
		apTrack("5", "Very Long Mix Session", 1200),
	}
	for _, tr := range bad {
		if autoplayCandidateOK(tr, req, nil) {
			t.Errorf("candidate %q passed filters, want rejected", tr.Title)
		}
	}
	if !autoplayCandidateOK(apTrack("6", "Alive", 200), req, nil) {
		t.Error(`"Alive" rejected by live word filter`)
	}
}

func TestSameSongFilter(t *testing.T) {
	recent := []model.Track{{ID: "a", Title: "Gerua", Artist: "Arijit Singh"}}
	if !sameSong(model.Track{ID: "b", Title: "Gerua (Official Video)", Artist: "Arijit Singh"}, recent) {
		t.Error("same song different upload not detected")
	}
	if sameSong(model.Track{ID: "c", Title: "Tum Hi Ho", Artist: "Arijit Singh"}, recent) {
		t.Error("different song by same artist flagged as same")
	}
}

func TestSoftShuffleGroupsOfThree(t *testing.T) {
	items := []int{0, 1, 2, 3, 4, 5, 6, 7, 8}
	softShuffle(items)
	for g := 0; g < 3; g++ {
		seen := map[int]bool{}
		for _, v := range items[g*3 : g*3+3] {
			if v/3 != g {
				t.Fatalf("item %d left its group of 3: %v", v, items)
			}
			seen[v] = true
		}
		if len(seen) != 3 {
			t.Fatalf("group %d not a permutation: %v", g, items)
		}
	}
}

func TestPreferLangMoodFallback(t *testing.T) {
	tracks := []model.Track{
		apTrack("1", "Random Song", 200),
		apTrack("2", "Hindi Romantic Song", 200),
	}
	out := preferLangMood(tracks, "hindi", "romantic")
	if out[0].ID != "2" {
		t.Fatalf("lang/mood match not preferred: %v", out)
	}
	out = preferLangMood(tracks, "tamil", "party")
	if out[0].ID != "1" {
		t.Fatalf("no-match fallback changed order: %v", out)
	}
	if q := langMoodQuery("hindi", "sad"); q != "hindi sad songs" {
		t.Fatalf("langMoodQuery = %q", q)
	}
}

// The buffer keeps 6 ready, pops in order, refills below 2, and
// a human-pick invalidation drops everything.
func TestAutoplayBufferFillPopInvalidate(t *testing.T) {
	var fetches atomic.Int32
	buf := newAutoplayBuffer(func(_ context.Context, req room.PickRequest, want int) ([]model.Track, error) {
		n := fetches.Add(1)
		var out []model.Track
		for i := 0; i < want; i++ {
			out = append(out, apTrack(fmt.Sprintf("f%d-%d", n, i),
				fmt.Sprintf("Candidate %d %d", n, i), 200))
		}
		return out, nil
	}, nil)
	req := room.PickRequest{ChatID: 1, Last: apTrack("seed", "Seed", 200),
		Exclude: map[string]bool{"seed": true}}
	first, err := buf.Pick(context.Background(), req)
	if err != nil || first.ID == "" {
		t.Fatalf("first pick: %v %v", first, err)
	}
	buf.mu.Lock()
	ready := len(buf.chats[1].tracks)
	buf.mu.Unlock()
	if ready != autoplayBufferSize-1 {
		t.Fatalf("ready after first pick = %d, want %d", ready, autoplayBufferSize-1)
	}
	// Pop down to the refill threshold; background refill tops up.
	for i := 0; i < 4; i++ {
		req.Exclude[first.ID] = true
		first, err = buf.Pick(context.Background(), req)
		if err != nil || first.ID == "" {
			t.Fatalf("pick %d: %v %v", i, first, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		buf.mu.Lock()
		ready = len(buf.chats[1].tracks)
		buf.mu.Unlock()
		if ready >= autoplayRefillBelow || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ready < autoplayRefillBelow {
		t.Fatalf("buffer did not refill, ready=%d fetches=%d", ready, fetches.Load())
	}
	buf.Invalidate(1)
	buf.mu.Lock()
	ready = len(buf.chats[1].tracks)
	buf.mu.Unlock()
	if ready != 0 {
		t.Fatalf("invalidate left %d candidates", ready)
	}
}

// Pop-time dedup: a buffered candidate that got queued meanwhile
// is skipped.
func TestAutoplayBufferPopDedup(t *testing.T) {
	buf := newAutoplayBuffer(func(_ context.Context, _ room.PickRequest, _ int) ([]model.Track, error) {
		return []model.Track{
			apTrack("dup", "Queued Meanwhile", 200),
			apTrack("ok", "Fresh Candidate", 200),
		}, nil
	}, nil)
	req := room.PickRequest{ChatID: 2, Last: apTrack("seed", "Seed", 200),
		Exclude: map[string]bool{"seed": true, "dup": true}}
	pick, err := buf.Pick(context.Background(), req)
	if err != nil || pick.ID != "ok" {
		t.Fatalf("pop dedup pick = %v %v, want ok", pick, err)
	}
}

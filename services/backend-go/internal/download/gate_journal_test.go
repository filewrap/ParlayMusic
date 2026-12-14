package download

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"parlay/backend-go/internal/store"
)

func TestJobGateDedupAndSemaphore(t *testing.T) {
	t.Setenv("PARLAY_DOWNLOAD_CONCURRENCY", "1")
	g := newJobGate()
	key := inflightKey("soulseek", 42, "  Björk   Jóga ")
	if key != inflightKey("soulseek", 42, "björk jóga") {
		t.Fatalf("key normalisation: %q", key)
	}
	if _, ok := g.claim(key, "run1"); !ok {
		t.Fatal("first claim refused")
	}
	if existing, ok := g.claim(key, "run2"); ok || existing != "run1" {
		t.Fatalf("dup claim = %q %v", existing, ok)
	}
	g.release(key)
	if _, ok := g.claim(key, "run2"); !ok {
		t.Fatal("claim after release refused")
	}
	// Semaphore bound 1: second acquire blocks until done/cancel.
	if err := g.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := g.acquire(ctx); err == nil {
		t.Fatal("second acquire past bound succeeded")
	}
	g.done()
	if err := g.acquire(context.Background()); err != nil {
		t.Fatalf("acquire after done: %v", err)
	}
	g.done()
}

func TestJournalSurvivesRestartAndCaps(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	j := newJournal(st)
	j.add(journalEntry{Key: "k1", Action: "download.soulseek",
		Payload: json.RawMessage(`{"query":"x"}`), ChatID: 7, Title: "x"})
	// Simulate restart: fresh journal over the same store.
	j2 := newJournal(st)
	entries := j2.list()
	if len(entries) != 1 || entries[0].Key != "k1" {
		t.Fatalf("after restart: %+v", entries)
	}
	// Bump persists; re-add (resume re-issue) keeps the count.
	bumped := j2.bumpAttempts(entries[0])
	if bumped.Attempts != 1 {
		t.Fatalf("bumped = %d", bumped.Attempts)
	}
	j2.add(journalEntry{Key: "k1", Action: "download.soulseek", Title: "x"})
	if got := j2.list()[0].Attempts; got != 1 {
		t.Fatalf("re-add reset attempts to %d", got)
	}
	j2.remove("k1")
	if len(j2.list()) != 0 {
		t.Fatal("remove left entry")
	}
}

func TestRegistryClientAliasSurvivesFinish(t *testing.T) {
	r := NewRegistry()
	run := r.NewRun(context.Background(), "soulseek", "x")
	r.SetClientID(run, "client-1")
	run.SetLossy(true, "mp3 320 kbps")
	run.Fail(r, "lossless miss")
	got, ok := r.Get("client-1")
	if !ok || got.ID != run.ID {
		t.Fatalf("alias lookup after finish: %v %v", got, ok)
	}
	snap := got.Snapshot()
	if snap["lossy_available"] != true {
		t.Fatalf("snapshot lossy = %v", snap["lossy_available"])
	}
}

package download

import (
	"context"
	"testing"
)

// Item 5: the core cancels by its client_run_id (the id on the
// Cancel button) via download.cancel — per-run, not per-chat.
func TestCancelByClientRunID(t *testing.T) {
	reg := NewRegistry()
	run := reg.NewRun(context.Background(), "download.youtube", "song")
	other := reg.NewRun(context.Background(), "download.youtube", "other")
	reg.SetClientID(run, "abc123client")
	run.SetChatID(-100)
	other.SetChatID(-100)

	cancelled, _, found := reg.Cancel("abc123client")
	if !cancelled || !found {
		t.Fatalf("Cancel(client id) = cancelled=%v found=%v", cancelled, found)
	}
	select {
	case <-run.Context().Done():
	default:
		t.Fatal("run context not cancelled")
	}
	select {
	case <-other.Context().Done():
		t.Fatal("unrelated run in same chat was cancelled too")
	default:
	}
	if got, ok := reg.Get("abc123client"); !ok || got != run {
		t.Fatal("Get(client id) did not resolve the alias")
	}
	// Unknown id: not found, nothing cancelled.
	if cancelled, _, found := reg.Cancel("nope"); cancelled || found {
		t.Fatal("unknown id reported cancelled/found")
	}
}

package spotify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

func companionSvc(t *testing.T, apiBase string) *Service {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Service{store: st, apiBase: apiBase,
		httpClient: &http.Client{Timeout: 5 * time.Second}}
}

func TestSkippageAndWhitelist(t *testing.T) {
	svc := companionSvc(t, "http://invalid")
	out, err := svc.handleSkippage(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"user_id":7,"args":"7"}`)})
	if err != nil {
		t.Fatal(err)
	}
	_ = out
	track := model.Track{ID: "t1", Title: "Song"}
	if r := svc.companionOnTrack(context.Background(), 7, track,
		"", "tok"); r != "" {
		t.Fatalf("first play skip reason %q", r)
	}
	if r := svc.companionOnTrack(context.Background(), 7, track,
		"", "tok"); r != "skippage" {
		t.Fatalf("replay skip reason %q, want skippage", r)
	}
	_, _ = svc.handleWhitelist(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"user_id":7,"args":"add damn"}`)})
	if !svc.profanityWhitelisted(7, "damn") {
		t.Fatal("whitelist not recorded")
	}
}

func TestMagicRemoval(t *testing.T) {
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				deleted = true
			}
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()
	svc := companionSvc(t, srv.URL)
	_, err := svc.handleMagic(context.Background(), uds.Request{
		Payload: json.RawMessage(
			`{"user_id":7,"args":"https://open.spotify.com/playlist/pl1234567890"}`)})
	if err != nil {
		t.Fatal(err)
	}
	svc.companionOnTrack(context.Background(), 7,
		model.Track{ID: "t9"}, "spotify:playlist:pl1234567890", "tok")
	if !deleted {
		t.Fatal("magic playlist removal not attempted")
	}
}

package chatbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

func TestChatHistoryAndCooldown(t *testing.T) {
	var gotMsgs int
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []message `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotMsgs = len(body.Messages)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{
						"role": "assistant", "content": "hello!"}},
				},
			})
		}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{store: st, baseURL: srv.URL, apiKey: "k",
		model: "m", client: srv.Client(),
		cooldown: map[int64]time.Time{}}
	req := uds.Request{Payload: json.RawMessage(
		`{"chat_id":1,"user_id":2,"text":"hi"}`)}
	out, err := svc.handleChat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["text"] != "hello!" {
		t.Fatalf("unexpected reply %v", out)
	}
	if gotMsgs != 2 { // system + user
		t.Fatalf("messages sent = %d, want 2", gotMsgs)
	}
	// Immediate second message hits the 2s cooldown.
	if _, err := svc.handleChat(context.Background(), req); err == nil {
		t.Fatal("expected cooldown error")
	}
	// History persisted (user+assistant).
	if h := svc.loadHistory(1); len(h) != 2 {
		t.Fatalf("history len = %d, want 2", len(h))
	}
	// Reset clears it.
	_, _ = svc.handleReset(context.Background(),
		uds.Request{Payload: json.RawMessage(`{"chat_id":1}`)})
	if h := svc.loadHistory(1); len(h) != 0 {
		t.Fatalf("history after reset = %d", len(h))
	}
}

func TestChatNoProvider(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{store: st, cooldown: map[int64]time.Time{}}
	_, err = svc.handleChat(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"chat_id":1,"user_id":2,"text":"hi"}`)})
	if err == nil {
		t.Fatal("expected engine_unavailable without provider")
	}
}

package ml

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// fakeMl is a minimal ml-python: answers requests, records actions.
type fakeMl struct {
	mu       sync.Mutex
	actions  []string
	payloads []map[string]any
}

func (f *fakeMl) snapshot() ([]string, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actions...), append([]map[string]any(nil), f.payloads...)
}

func startFakeMl(t *testing.T, b *Broker) *fakeMl {
	t.Helper()
	conn := pipePeer(t, b)
	f := &fakeMl{}
	go func() {
		defer conn.Close()
		for {
			raw, err := uds.ReadFrame(conn)
			if err != nil {
				return
			}
			var frame struct {
				RequestID int64          `json:"request_id"`
				Action    string         `json:"action"`
				Payload   map[string]any `json:"payload"`
			}
			_ = json.Unmarshal(raw, &frame)
			f.mu.Lock()
			f.actions = append(f.actions, frame.Action)
			f.payloads = append(f.payloads, frame.Payload)
			f.mu.Unlock()
			data := map[string]any{"ok": true}
			if frame.Action == "ml.recommend" {
				data = map[string]any{"session_id": "s1", "items": []any{
					map[string]any{"rank": 1, "why_text": "w", "track": map[string]any{
						"id": "youtube:abc123", "source": "youtube", "title": "Song"}},
					map[string]any{"rank": 2, "why_text": "seed", "track": map[string]any{
						"id": "owner_mehrama", "source": "youtube", "title": "Seed"}},
				}}
			}
			resp, _ := json.Marshal(map[string]any{
				"type": "response", "request_id": frame.RequestID,
				"ok": true, "data": data})
			_ = uds.WriteFrame(conn, resp)
		}
	}()
	return f
}

func testBroker(t *testing.T) (*Broker, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sock := filepath.Join(dir, "parlay-ml.sock")
	server := uds.NewServer(filepath.Join(dir, "backend.sock"))
	b := New(sock, st, server)
	t.Cleanup(b.Close)
	return b, st, sock
}

func TestOutboxDrainsInOrderAndAcks(t *testing.T) {
	b, st, _ := testBroker(t)
	track := model.Track{ID: "abc123", Source: "youtube", Title: "Song", DurationSec: 200}
	// ML down: recording queues, nothing lost.
	b.RecordStarted(-100, track, 7, "play")
	b.RecordEnded(-100, track, 7, 190, "natural")
	if st.MlOutboxDepth() != 3 { // catalog + started + ended
		t.Fatalf("depth = %d, want 3", st.MlOutboxDepth())
	}
	fake := startFakeMl(t, b)
	b.Flush(context.Background())
	if st.MlOutboxDepth() != 0 {
		t.Fatalf("depth after flush = %d", st.MlOutboxDepth())
	}
	actions, payloads := fake.snapshot()
	want := []string{"catalog.upsert", "interaction.record", "interaction.record"}
	if len(actions) != len(want) {
		t.Fatalf("actions %v", actions)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Fatalf("action %d = %s want %s", i, actions[i], want[i])
		}
	}
	ended := payloads[2]["events"].([]any)[0].(map[string]any)
	if ended["kind"] != "TrackEnded" || ended["requested_by"].(float64) != 7 ||
		ended["position_sec"].(float64) != 190 || ended["end_reason"] != "natural" {
		t.Fatalf("ended payload %v", ended)
	}
	if ended["track"].(map[string]any)["id"] != "youtube:abc123" {
		t.Fatalf("canonical id missing: %v", ended["track"])
	}
}

func TestRecommendDropsSeedAndMintsToken(t *testing.T) {
	b, _, _ := testBroker(t)
	startFakeMl(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := b.proxyEnriched(ctx, uds.Request{Action: "ml.recommend",
		Payload: json.RawMessage(`{"user_id":7,"chat_id":-100}`)})
	if err != nil {
		t.Fatal(err)
	}
	items := out.(map[string]any)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("seed row not dropped: %v", items)
	}
	item := items[0].(map[string]any)
	token, _ := item["token"].(string)
	if len(token) != 16 {
		t.Fatalf("token %q", token)
	}
	if item["track"].(map[string]any)["url"] !=
		"https://www.youtube.com/watch?v=abc123" {
		t.Fatalf("discovery hydration missing url: %v", item["track"])
	}
	resolved, err := b.resolve(ctx, uds.Request{
		UserID: 7, HasUserID: true, ChatID: -100, HasChatID: true, Payload: json.RawMessage(`{"token":"` + token + `"}`)})
	if err != nil || resolved.(map[string]any)["session_id"] != "s1" {
		t.Fatalf("resolve %v %v", resolved, err)
	}
}

func TestFeedbackQueuesWhenMlDown(t *testing.T) {
	b, st, _ := testBroker(t)
	out, err := b.feedback(context.Background(), uds.Request{
		Payload: json.RawMessage(
			`{"user_id":7,"track_id":"youtube:abc123","signal":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status"] != "queued" || st.MlOutboxDepth() != 1 {
		t.Fatalf("feedback not queued: %v depth %d", out, st.MlOutboxDepth())
	}
}

func TestCanonicalAndSeed(t *testing.T) {
	if got := CanonicalTrackID(model.Track{ID: "yt:xyz", Source: "youtube"}); got != "youtube:xyz" {
		t.Fatal(got)
	}
	if !isSeedID("owner_mehrama") || isSeedID("youtube:abc") {
		t.Fatal("seed check")
	}
}

// Step 6 merge: compass +/- rows in feedback_outbox forward to
// Parlay-ML once (same event_id); play/click rows are skipped
// (playback arrives via interaction.record — no double-count).
func TestSharedFeedbackForwardsOnlySignals(t *testing.T) {
	b, st, _ := testBroker(t)
	for _, ev := range []store.FeedbackEvent{
		{EventID: "e-play", UserID: 7, TrackID: "youtube:a", EventType: "play"},
		{EventID: "e-plus", UserID: 7, TrackID: "youtube:a", EventType: "positive"},
		{EventID: "e-click", UserID: 7, TrackID: "youtube:b", EventType: "click"},
		{EventID: "e-minus", UserID: 7, TrackID: "youtube:b", EventType: "dislike"},
	} {
		if _, err := st.AppendFeedbackEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	fake := startFakeMl(t, b)
	b.FlushSharedFeedback(context.Background())
	actions, payloads := fake.snapshot()
	if len(actions) != 2 || actions[0] != "ml.feedback" ||
		actions[1] != "ml.feedback" {
		t.Fatalf("actions %v, want 2x ml.feedback", actions)
	}
	if payloads[0]["event_id"] != "e-plus" ||
		payloads[0]["signal"].(float64) != 1 ||
		payloads[1]["event_id"] != "e-minus" ||
		payloads[1]["signal"].(float64) != -1 {
		t.Fatalf("payloads %v", payloads)
	}
	if got := st.MlFeedbackCursor(); got != 4 {
		t.Fatalf("cursor = %d, want 4", got)
	}
	// Replay from persisted cursor forwards nothing again.
	b.FlushSharedFeedback(context.Background())
	actions, _ = fake.snapshot()
	if len(actions) != 2 {
		t.Fatalf("replay forwarded again: %v", actions)
	}
}

// Step 6 merge: CompassDelivery routes to the compass broker
// handler over the shared ml connection, not raw to core.
func TestCompassDeliveryRoutedToCompassHandler(t *testing.T) {
	b, _, _ := testBroker(t)
	var gotEvent string
	var gotData json.RawMessage
	b.SetEventHandler(func(event string, data json.RawMessage) {
		gotEvent, gotData = event, data
	})
	b.onEvent("CompassDelivery", 7, json.RawMessage(`{"delivery_id":"d1","user_id":"7","items":[]}`))
	if gotEvent != "CompassDelivery" || len(gotData) == 0 {
		t.Fatalf("handler got %q %s", gotEvent, gotData)
	}
}

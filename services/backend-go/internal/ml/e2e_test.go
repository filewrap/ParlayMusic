package ml

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/uds"
)

// TestRealMlPython runs only when PARLAY_ML_E2E_SOCKET points at a
// live ml-python daemon (manual/local E2E, not CI).
func TestRealMlPython(t *testing.T) {
	sock := os.Getenv("PARLAY_ML_E2E_SOCKET")
	if sock == "" {
		t.Skip("PARLAY_ML_E2E_SOCKET unset")
	}
	b, st, _ := testBroker(t)
	b.socketPath = sock
	track := model.Track{ID: "dQw4w9WgXcQ", Source: "youtube",
		Title: "Song", Artist: "Artist", DurationSec: 200}
	b.RecordStarted(-100, track, 7, "play")
	b.RecordEnded(-100, track, 7, 190, "natural")
	for _, id := range []string{"aaaaaaaaaaa", "bbbbbbbbbbb", "ccccccccccc",
		"ddddddddddd", "eeeeeeeeeee", "fffffffffff"} {
		b.RecordStarted(-100, model.Track{ID: id, Source: "youtube",
			Title: "Song " + id, Artist: "Artist", DurationSec: 200}, 8, "play")
	}
	b.Flush(context.Background())
	if st.MlOutboxDepth() != 0 {
		t.Fatalf("outbox not drained: %d", st.MlOutboxDepth())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := b.proxyEnriched(ctx, uds.Request{Action: "ml.recommend",
		Payload: json.RawMessage(`{"user_id":7,"chat_id":-100,"top_k":3}`)})
	if err != nil {
		t.Fatal(err)
	}
	items := out.(map[string]any)["items"].([]any)
	if len(items) == 0 {
		t.Fatal("no rec items from real ml-python")
	}
	token := items[0].(map[string]any)["token"].(string)
	fb, err := b.feedback(ctx, uds.Request{Payload: json.RawMessage(
		`{"user_id":7,"chat_id":-100,"token":"` + token + `","signal":1}`)})
	if err != nil || fb.(map[string]any)["status"] != "recorded" {
		t.Fatalf("feedback %v %v", fb, err)
	}
}

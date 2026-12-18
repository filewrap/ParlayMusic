package ml

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/uds"
)

// A full-duplex peer using the production length-prefixed protocol. net.Pipe
// keeps this test deterministic without relying on an OS socket or live daemon.
func pipePeer(t *testing.T, b *Broker) net.Conn {
	t.Helper()
	local, remote := net.Pipe()
	b.mu.Lock()
	b.conn = local
	b.workers.Add(1)
	b.mu.Unlock()
	go func() { defer b.workers.Done(); b.readLoop(local) }()
	t.Cleanup(func() { _ = remote.Close() })
	return remote
}

func TestPushCanAcknowledgeOverSameConnection(t *testing.T) {
	b, _, _ := testBroker(t)
	peer := pipePeer(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	b.SetEventHandler(func(_ string, _ json.RawMessage) {
		_, err := b.Call(ctx, "compass.delivery_result", map[string]any{"delivery_id": "sample"})
		result <- err
	})
	if err := uds.WriteFrame(peer, []byte(`{"type":"event","event":"CompassDelivery","data":{}}`)); err != nil {
		t.Fatal(err)
	}
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	raw, err := uds.ReadFrame(peer)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		ID     int64  `json:"request_id"`
		Action string `json:"action"`
	}
	if err = json.Unmarshal(raw, &req); err != nil || req.Action != "compass.delivery_result" {
		t.Fatalf("request %s: %v", raw, err)
	}
	reply, _ := json.Marshal(map[string]any{"type": "response", "request_id": req.ID, "ok": true, "data": map[string]bool{"accepted": true}})
	if err = uds.WriteFrame(peer, reply); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("event could not obtain its own response")
	}
}

func TestCancelDuringWriteReturnsPromptly(t *testing.T) {
	b, _, _ := testBroker(t)
	_ = pipePeer(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := b.Call(ctx, "ml.ping", nil); done <- err }()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled call succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled call blocked")
	}
}

func TestFeedbackDoesNotReportQueuedIfStoreIsClosed(t *testing.T) {
	b, st, _ := testBroker(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := b.feedback(context.Background(), uds.Request{Payload: []byte(`{"user_id":7,"track_id":"youtube:item","signal":1}`)})
	if err == nil || out != nil {
		t.Fatalf("feedback reported saved despite failed write: %v %v", out, err)
	}
}

func TestRecommendationScopeAndExpiry(t *testing.T) {
	b, st, _ := testBroker(t)
	scope := map[string]any{"user_id": int64(7), "chat_id": int64(-100)}
	token, err := b.mintToken(map[string]any{"track": map[string]any{"id": "youtube:item"}}, "session", 7, -100)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.resolveToken(token, scope); !ok {
		t.Fatal("valid owner cannot use pick")
	}
	for _, check := range []map[string]any{{"user_id": 8, "chat_id": -100}, {"user_id": 7, "chat_id": -200}, {}} {
		if _, ok := b.resolveToken(token, check); ok {
			t.Fatal("pick was not scoped to its recipient and room")
		}
	}
	old, _ := json.Marshal(recItem{UserID: 7, ChatID: -100, CreatedAt: time.Now().Add(-recTokenTTL).Unix()})
	if err := st.PutMlRec(token, old); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.resolveToken(token, scope); ok {
		t.Fatal("expired pick is still active")
	}
}

func TestCatalogStoresOnlyPublicLandingURLs(t *testing.T) {
	local := model.Track{ID: "catalog:12", Source: "catalog", URL: "https://library.example/song?format=flac", StreamURL: "https://library.example/raw"}
	if got := trackPayload(local)["url"]; got != "" {
		t.Fatalf("private library URL retained: %v", got)
	}
	public := model.Track{ID: "youtube:sample", URL: "https://www.youtube.com/watch?v=sample&feature=share"}
	if got := trackPayload(public)["url"]; got != "https://www.youtube.com/watch?v=sample" {
		t.Fatalf("unexpected canonical URL: %v", got)
	}
}

func TestRejectedRecordRetainedWithoutBlockingNext(t *testing.T) {
	b, st, _ := testBroker(t)
	if err := st.EnqueueMl("a", "bad-row", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueueMl("b", "ml.feedback", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	peer := pipePeer(t, b)
	done := make(chan error, 1)
	go func() {
		for i := range 2 {
			raw, err := uds.ReadFrame(peer)
			if err != nil {
				done <- err
				return
			}
			var req struct {
				ID int64 `json:"request_id"`
			}
			if err = json.Unmarshal(raw, &req); err != nil {
				done <- err
				return
			}
			reply := map[string]any{"type": "response", "request_id": req.ID, "ok": i == 1}
			if i == 0 {
				reply["error"] = map[string]string{"code": "bad_request", "message": "unsupported action"}
			} else {
				reply["data"] = map[string]bool{"ok": true}
			}
			buf, _ := json.Marshal(reply)
			if err = uds.WriteFrame(peer, buf); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	b.Flush(ctx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := st.MlRejectedDepth(); n != 1 {
		t.Fatalf("rejected count %d", n)
	}
	if n := st.MlOutboxDepth(); n != 0 {
		t.Fatalf("FIFO left %d", n)
	}
}

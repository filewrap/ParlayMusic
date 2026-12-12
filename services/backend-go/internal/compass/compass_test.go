package compass

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// fakeML is an in-memory ml-python stand-in recording every call.
type fakeML struct {
	calls   []string
	handler func(event string, data json.RawMessage)
	down    bool
}

func (f *fakeML) SetEventHandler(fn func(event string, data json.RawMessage)) {
	f.handler = fn
}

func (f *fakeML) Call(_ context.Context, action string, payload any) (json.RawMessage, error) {
	f.calls = append(f.calls, action)
	if f.down {
		return nil, errors.New("dial unix /nope: no such file")
	}
	body, _ := json.Marshal(payload)
	var p map[string]any
	_ = json.Unmarshal(body, &p)
	switch action {
	case "compass.prefs.set":
		return json.RawMessage(`{"preference":{"enabled":true,"recommendation_count":10}}`), nil
	case "compass.status":
		return json.RawMessage(`{"model_version":"bpr-test","preference":null}`), nil
	case "compass.recommend":
		return json.RawMessage(`{"items":[{"id":"youtube:a","title":"Alpha","source_url":"https://youtu.be/a","score":0.5,"reason":"cold-start chart fallback","model_version":"bpr-test"}]}`), nil
	case "compass.feedback", "compass.event":
		return json.RawMessage(`{"accepted":true}`), nil
	case "compass.reset", "compass.delete", "compass.delivery_result":
		return json.RawMessage(`{"ok":true}`), nil
	}
	return nil, &mlError{Code: "not_found", Message: "unknown action " + action}
}

func testBroker(t *testing.T) (*Broker, *fakeML, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ml := &fakeML{}
	srv := uds.NewServer(filepath.Join(t.TempDir(), "core.sock"))
	return NewBroker(st, srv, ml), ml, st
}

func req(payload string) uds.Request {
	return uds.Request{Payload: json.RawMessage(payload)}
}

func TestPrefsOnRequiresPrivateAndConsent(t *testing.T) {
	b, ml, st := testBroker(t)
	ctx := context.Background()

	if _, err := b.prefs(ctx, req(`{"user_id":7,"op":"on","is_private":false}`)); err == nil {
		t.Fatal("on in group must fail")
	}
	if _, err := b.prefs(ctx, req(`{"user_id":7,"op":"on","is_private":true}`)); err == nil {
		t.Fatal("on without consent must fail")
	}
	if len(ml.calls) != 0 {
		t.Fatalf("ML must not be called on rejected on, got %v", ml.calls)
	}
	if err := st.SetCompassConsent(7, true); err != nil {
		t.Fatal(err)
	}
	out, err := b.prefs(ctx, req(`{"user_id":7,"op":"on","is_private":true}`))
	if err != nil {
		t.Fatalf("on with consent: %v", err)
	}
	if out.(map[string]any)["op"] != "on" {
		t.Fatalf("unexpected prefs response %v", out)
	}
	// count: Parlay semantics — no private/consent check, 1..10 only.
	if _, err := b.prefs(ctx, req(`{"user_id":8,"op":"count","count":11}`)); err == nil {
		t.Fatal("count 11 must fail")
	}
	if _, err := b.prefs(ctx, req(`{"user_id":8,"op":"count","count":3}`)); err != nil {
		t.Fatalf("count 3: %v", err)
	}
}

func TestSuggestionsFeedbackTokenFlowAndOutbox(t *testing.T) {
	b, _, st := testBroker(t)
	ctx := context.Background()

	out, err := b.suggestions(ctx, req(`{"user_id":7}`))
	if err != nil {
		t.Fatalf("suggestions: %v", err)
	}
	items := out.(map[string]any)["items"].([]Item)
	if len(items) != 1 || items[0].PlusToken == "" || items[0].MinusToken == "" {
		t.Fatalf("items without tokens: %+v", items)
	}
	// Wrong owner is refused.
	if _, err := b.feedback(ctx, req(
		`{"user_id":9,"token":"`+items[0].PlusToken+`"}`)); err == nil {
		t.Fatal("wrong-owner feedback must fail")
	}
	fb, err := b.feedback(ctx, req(
		`{"user_id":7,"token":"`+items[0].PlusToken+`"}`))
	if err != nil {
		t.Fatalf("feedback: %v", err)
	}
	if fb.(map[string]any)["accepted"] != true {
		t.Fatalf("feedback not accepted: %v", fb)
	}
	// Re-tap is idempotent from the saved result.
	fb2, err := b.feedback(ctx, req(
		`{"user_id":7,"token":"`+items[0].PlusToken+`"}`))
	if err != nil || fb2.(map[string]any)["accepted"] != true {
		t.Fatalf("re-tap: %v %v", fb2, err)
	}
	// Exactly one shared-stream row, canonical track id.
	events, err := st.FeedbackEventsAfter(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].TrackID != "youtube:a" ||
		events[0].EventType != "positive" || events[0].UserID != 7 {
		t.Fatalf("outbox rows: %+v", events)
	}
	// Unknown token expires honestly.
	if _, err := b.feedback(ctx, req(`{"user_id":7,"token":"nope"}`)); err == nil {
		t.Fatal("unknown token must fail")
	}
}

func TestDeleteClearsConsentAndTokens(t *testing.T) {
	b, _, st := testBroker(t)
	ctx := context.Background()
	_ = st.SetCompassConsent(7, true)
	out, err := b.suggestions(ctx, req(`{"user_id":7}`))
	if err != nil {
		t.Fatal(err)
	}
	token := out.(map[string]any)["items"].([]Item)[0].PlusToken
	if _, err := b.deleteUser(ctx, req(`{"user_id":7}`)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if ok, _ := st.CompassConsent(7); ok {
		t.Fatal("consent survived delete")
	}
	if _, found, _ := st.GetCompassCallback(token); found {
		t.Fatal("callback token survived delete")
	}
}

func TestMLDownIsEngineUnavailableNotEmpty(t *testing.T) {
	b, ml, _ := testBroker(t)
	ml.down = true
	_, err := b.suggestions(context.Background(), req(`{"user_id":7}`))
	var he *uds.HandlerError
	if !errors.As(err, &he) || he.Code != uds.ErrEngineUnavailable {
		t.Fatalf("want engine_unavailable, got %v", err)
	}
}

func TestDeliveryConsentGateAndBlockedClearsConsent(t *testing.T) {
	b, ml, st := testBroker(t)
	delivery := json.RawMessage(
		`{"delivery_id":"d1","user_id":"7","title":"picks","items":[{"id":"youtube:a","title":"Alpha"}]}`)
	// No consent: broker answers blocked to ML, emits nothing.
	b.onMLEvent("CompassDelivery", delivery)
	found := false
	for _, c := range ml.calls {
		if c == "compass.delivery_result" {
			found = true
		}
	}
	if !found {
		t.Fatalf("blocked delivery_result not forwarded, calls=%v", ml.calls)
	}
	// Core reporting blocked clears consent.
	_ = st.SetCompassConsent(7, true)
	if _, err := b.deliveryResult(context.Background(),
		req(`{"delivery_id":"d2","user_id":7,"ok":false,"blocked":true}`)); err != nil {
		t.Fatalf("deliveryResult: %v", err)
	}
	if ok, _ := st.CompassConsent(7); ok {
		t.Fatal("blocked delivery must clear consent")
	}
}

func TestMembershipAuditRoundTrip(t *testing.T) {
	b, _, _ := testBroker(t)
	ctx := context.Background()
	out, err := b.membershipEvent(ctx, req(
		`{"account_id":42,"action":"added","chat_id":-1001,"chat_title":"Group","adder_id":7,"adder_name":"kailashhh"}`))
	if err != nil {
		t.Fatalf("membershipEvent: %v", err)
	}
	row := out.(map[string]any)["audit"].(store.MembershipAudit)
	if row.Seq == 0 || row.AdderID != 7 || row.ChatTitle != "Group" {
		t.Fatalf("audit row: %+v", row)
	}
	// Removal drops the adder (Parlay removed()).
	out, err = b.membershipEvent(ctx, req(
		`{"account_id":42,"action":"removed","chat_id":-1001,"adder_id":7}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["audit"].(store.MembershipAudit).AdderID != 0 {
		t.Fatal("removal must record adder as unknown")
	}
	list, err := b.membershipList(ctx, req(`{"limit":10}`))
	if err != nil {
		t.Fatal(err)
	}
	rows := list.(map[string]any)["audit"].([]store.MembershipAudit)
	if len(rows) != 2 || rows[0].Action != "removed" {
		t.Fatalf("audit list newest-first: %+v", rows)
	}
	if _, err := b.membershipEvent(ctx, req(
		`{"action":"maybe","chat_id":-1}`)); err == nil {
		t.Fatal("bad action must fail")
	}
}

func TestActivityMergeNotifyOnceAndStatusText(t *testing.T) {
	b, _, _ := testBroker(t)
	ctx := context.Background()

	out, err := b.activityGet(ctx, req(`{"account_id":42,"chat_id":-1001}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status_text"] != "No activity recorded for this chat." {
		t.Fatalf("empty status: %v", out)
	}
	out, err = b.activityUpdate(ctx, req(
		`{"account_id":42,"chat_id":-1001,"call_id":555,"call_state":"active","membership":"joined","transport":true,"version":3}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status_text"] !=
		"Voice chat active; account joined; media transport connected." {
		t.Fatalf("status text: %v", out)
	}
	if out.(map[string]any)["notify_unavailable"] != false {
		t.Fatal("no reason, no notify")
	}
	// Partial merge: only membership/reason change, call survives.
	out, err = b.activityUpdate(ctx, req(
		`{"account_id":42,"chat_id":-1001,"membership":"left","transport":false,"unavailable_reason":"self_removed"}`))
	if err != nil {
		t.Fatal(err)
	}
	row := out.(map[string]any)["activity"].(store.VCActivity)
	if row.CallID != 555 || row.CallState != "active" {
		t.Fatalf("merge lost fields: %+v", row)
	}
	if out.(map[string]any)["notify_unavailable"] != true {
		t.Fatal("new reason must notify once")
	}
	out, err = b.activityUpdate(ctx, req(
		`{"account_id":42,"chat_id":-1001,"unavailable_reason":"self_removed"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["notify_unavailable"] != false {
		t.Fatal("same reason must not re-notify")
	}
	// Transport reset on restart.
	if _, err := b.activityTransport(ctx, req(
		`{"account_id":42,"chat_id":-1001,"connected":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.activityReset(ctx, req(`{"account_id":42}`)); err != nil {
		t.Fatal(err)
	}
	out, err = b.activityGet(ctx, req(`{"account_id":42,"chat_id":-1001}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["activity"].(store.VCActivity).Transport {
		t.Fatal("transport survived reset")
	}
}

func TestDeliveryChatIDPrefersGroup(t *testing.T) {
	b, _, st := testBroker(t)
	// No group room known: DM fallback.
	if got := b.deliveryChatID(7); got != 7 {
		t.Fatalf("no room: got %d want DM 7", got)
	}
	// Most recently updated group room wins when none playing.
	_ = st.PutRoom(model.RoomState{ChatID: -1001, UpdatedAt: 10})
	_ = st.PutRoom(model.RoomState{ChatID: -1002, UpdatedAt: 20})
	if got := b.deliveryChatID(7); got != -1002 {
		t.Fatalf("latest room: got %d want -1002", got)
	}
	// Playing group room wins over a newer idle one.
	_ = st.PutRoom(model.RoomState{ChatID: -1001, UpdatedAt: 10, Playing: true})
	if got := b.deliveryChatID(7); got != -1001 {
		t.Fatalf("playing room: got %d want -1001", got)
	}
}

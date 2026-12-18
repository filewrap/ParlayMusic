package listenroom

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"parlay/backend-go/internal/store"
)

func testService(t *testing.T, hooks Hooks) *Service {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if hooks.Search == nil {
		hooks.Search = func(ctx context.Context, query string) ([]Track, error) {
			d := 180.0
			return []Track{{ID: "youtube:dQw4w9WgXcQ", Title: "Song " + query,
				SourceURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ", Duration: &d}}, nil
		}
	}
	return New(st, hooks)
}

func act(t *testing.T, s *Service, roomID string, userID, rev int64, actionID, action, payload string) *ActionResult {
	t.Helper()
	res, err := s.Action(context.Background(), roomID, userID, actionID, rev, action, json.RawMessage(payload), nil)
	if err != nil {
		t.Fatalf("action %s: %v", action, err)
	}
	return res
}

func actErr(t *testing.T, s *Service, roomID string, userID, rev int64, actionID, action, payload string) *Error {
	t.Helper()
	_, err := s.Action(context.Background(), roomID, userID, actionID, rev, action, json.RawMessage(payload), nil)
	re, ok := err.(*Error)
	if !ok {
		t.Fatalf("action %s: want room error, got %v", action, err)
	}
	return re
}

func TestPersonalRoomLifecycleAndIdempotency(t *testing.T) {
	s := testService(t, Hooks{})
	ctx := context.Background()
	invited := int64(2)
	snap, err := s.CreatePersonal(ctx, 1, &invited, 7200)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 1 || snap.Settings.Capacity != 2 || !snap.Settings.OwnerLock {
		t.Fatalf("bad create snapshot %+v", snap)
	}
	// Invite-only: user 3 rejected, user 2 admitted.
	if _, err := s.Join(ctx, snap.ID, User{ID: 3, FirstName: "C"}, "", nil); err == nil ||
		err.(*Error).Code != "not_invited" {
		t.Fatalf("want not_invited, got %v", err)
	}
	joined, err := s.Join(ctx, snap.ID, User{ID: 2, FirstName: "B"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rev := joined.Revision
	// Owner lock: participant cannot queue.
	if re := actErr(t, s, snap.ID, 2, rev, "a1", "queue_add", `{"query":"x"}`); re.Code != "queue_forbidden" {
		t.Fatalf("want queue_forbidden, got %s", re.Code)
	}
	// Owner queues; replay returns stored snapshot, no double queue.
	res := act(t, s, snap.ID, 1, rev, "a2", "queue_add", `{"query":"hello"}`)
	if res.Snapshot.Playback.Track == nil || res.Snapshot.Playback.Status != "playing" {
		t.Fatalf("queue_add did not start playback %+v", res.Snapshot.Playback)
	}
	replay := act(t, s, snap.ID, 1, rev, "a2", "queue_add", `{"query":"hello"}`)
	if replay.Snapshot.Revision != res.Snapshot.Revision {
		t.Fatalf("replay revision %d != %d", replay.Snapshot.Revision, res.Snapshot.Revision)
	}
	// Same action_id, different payload -> 409 reuse.
	if re := actErr(t, s, snap.ID, 1, rev, "a2", "queue_add", `{"query":"other"}`); re.Code != "action_id_reused" || re.Status != 409 {
		t.Fatalf("want action_id_reused 409, got %+v", re)
	}
	// Stale revision -> 409 + fresh snapshot.
	stale := actErr(t, s, snap.ID, 1, rev, "a3", "pause", `{}`)
	if stale.Code != "stale_revision" || stale.Snapshot == nil || stale.Snapshot.Revision != res.Snapshot.Revision {
		t.Fatalf("want stale_revision with snapshot, got %+v", stale)
	}
	// Queue second, pause, resume, skip rolls to queued track.
	rev = res.Snapshot.Revision
	res = act(t, s, snap.ID, 1, rev, "a4", "queue_add", `{"query":"second"}`)
	if len(res.Snapshot.Playback.Queue) != 1 {
		t.Fatalf("want 1 queued, got %+v", res.Snapshot.Playback)
	}
	res = act(t, s, snap.ID, 1, res.Snapshot.Revision, "a5", "pause", `{}`)
	if res.Snapshot.Playback.Status != "paused" {
		t.Fatal("pause failed")
	}
	res = act(t, s, snap.ID, 1, res.Snapshot.Revision, "a6", "skip", `{}`)
	if res.Snapshot.Playback.Track == nil || !strings.Contains(res.Snapshot.Playback.Track.Title, "second") {
		t.Fatalf("skip did not advance %+v", res.Snapshot.Playback)
	}
	// Appearance + moderator delegation.
	res = act(t, s, snap.ID, 2, res.Snapshot.Revision, "a7", "appearance", `{"avatar":"tall","outfit":"mint"}`)
	if m := memberOf(&roomRecord{Data: roomData{Members: res.Snapshot.Members}}, 2); m.Avatar != "tall" || m.Outfit != "mint" {
		t.Fatalf("appearance not stored %+v", m)
	}
	res = act(t, s, snap.ID, 1, res.Snapshot.Revision, "a8", "moderator", `{"user_id":2,"enabled":true}`)
	if res.Snapshot.Members[1].Role != "moderator" {
		t.Fatal("moderator delegation failed")
	}
	// Owner leave ends the room.
	res = act(t, s, snap.ID, 1, res.Snapshot.Revision, "a9", "leave", `{}`)
	if res.Snapshot.State != "ended" {
		t.Fatal("owner leave must end personal room")
	}
	if _, err := s.Snapshot(ctx, snap.ID, 1, nil); err == nil || err.(*Error).Status != 410 {
		t.Fatalf("ended room snapshot want 410, got %v", err)
	}
}

func TestPasswordKickReentry(t *testing.T) {
	s := testService(t, Hooks{})
	ctx := context.Background()
	snap, _ := s.CreatePersonal(ctx, 1, nil, 7200)
	res := act(t, s, snap.ID, 1, snap.Revision, "s1", "settings",
		`{"capacity":5,"password":"secret","owner_lock":false,"queue_all":true,"theme":"sunset","tv_size":"large"}`)
	if !res.Snapshot.Settings.PasswordRequired || res.Snapshot.Settings.Theme != "sunset" {
		t.Fatalf("settings not applied %+v", res.Snapshot.Settings)
	}
	if _, err := s.Join(ctx, snap.ID, User{ID: 2}, "wrong", nil); err == nil || err.(*Error).Code != "wrong_password" {
		t.Fatalf("want wrong_password, got %v", err)
	}
	joined, err := s.Join(ctx, snap.ID, User{ID: 2, FirstName: "B"}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	// queue_all + no owner lock: participant can queue and control.
	res = act(t, s, snap.ID, 2, joined.Revision, "q1", "queue_add", `{"query":"x"}`)
	// Kick, then re-entry flow.
	res = act(t, s, snap.ID, 1, res.Snapshot.Revision, "k1", "kick", `{"user_id":2}`)
	if len(res.Snapshot.Members) != 1 {
		t.Fatal("kick failed")
	}
	if _, err := s.Join(ctx, snap.ID, User{ID: 2}, "secret", nil); err == nil || err.(*Error).Code != "reentry_required" {
		t.Fatalf("want reentry_required, got %v", err)
	}
	pending := act(t, s, snap.ID, 2, 0, "r1", "request_reentry", `{}`)
	if !pending.Pending {
		t.Fatal("request_reentry must return pending")
	}
	ownerSnap, err := s.Snapshot(ctx, snap.ID, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ownerSnap.PendingReentry) != 1 {
		t.Fatalf("owner must see pending reentry %+v", ownerSnap.PendingReentry)
	}
	res = act(t, s, snap.ID, 1, ownerSnap.Revision, "r2", "approve_reentry", `{"user_id":2}`)
	if _, err := s.Join(ctx, snap.ID, User{ID: 2, FirstName: "B"}, "secret", nil); err != nil {
		t.Fatalf("rejoin after approval: %v", err)
	}
	_ = res
}

func TestGroupRoomMembershipCacheAndPlayback(t *testing.T) {
	var played []string
	searches := 0
	s := testService(t, Hooks{
		Search: func(context.Context, string) ([]Track, error) { searches++; return nil, nil },
		Playback: func(ctx context.Context, chatID int64, action string, track *Track, userID int64) (*Playback, error) {
			played = append(played, action)
			d := 100.0
			return &Playback{Track: &Track{ID: "file:fixture", Title: "T",
				SourceURL: "/dummy/source", Thumbnail: "https://example.invalid/thumbnail", Duration: &d},
				Status: "paused", Queue: []Track{{ID: "file:queued", Title: "Q", SourceURL: "/dummy/queue"}}}, nil
		},
	})
	ctx := context.Background()
	// No membership fact: fail-closed.
	if _, err := s.EnsureGroup(ctx, -100, 55, 1, nil); err == nil || err.(*Error).Code != "not_group_member" {
		t.Fatalf("want not_group_member, got %v", err)
	}
	// Core-verified facts cached for gateway + ensure.
	if err := s.RecordMembership(1, -100, true, true, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMembership(2, -100, true, false, time.Minute); err != nil {
		t.Fatal(err)
	}
	snap, err := s.EnsureGroup(ctx, -100, 55, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Kind != "group" || snap.Settings.Capacity != 15 || !snap.Permissions.ManageSettings {
		t.Fatalf("bad group snapshot %+v", snap)
	}
	joined, err := s.Join(ctx, snap.ID, User{ID: 2, FirstName: "B"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Non-authority cannot change settings or close.
	if re := actErr(t, s, snap.ID, 2, joined.Revision, "g1", "settings", `{"capacity":10}`); re.Code != "owner_lock" {
		t.Fatalf("want owner_lock, got %s", re.Code)
	}
	// Browser search cannot enqueue or force-play into Telegram VC.
	for _, action := range []string{"queue_add", "force_play"} {
		if re := actErr(t, s, snap.ID, 1, joined.Revision, "g-rejected-"+action, action, `{"query":"x"}`); re.Code != "unsupported_source" || re.Status != 422 {
			t.Fatalf("expected unsupported source from %s, got %s", action, re.Code)
		}
	}
	if searches != 0 || len(played) != 0 || joined.Permissions.Queue {
		t.Fatal("group room advertised or invoked browser search/queue")
	}
	// Authority can still control authorized audio in the Telegram call.
	res := act(t, s, snap.ID, 1, joined.Revision, "g2", "pause", `{}`)
	pb := res.Snapshot.Playback
	if len(played) != 1 || played[0] != "pause" || pb.Status != "paused" || pb.Track == nil || pb.Track.Title != "T" || len(pb.Queue) != 1 || pb.Queue[0].Title != "Q" {
		t.Fatalf("group playback bridge failed played=%v snap=%+v", played, pb)
	}
	if pb.Track.SourceURL != "" || pb.Track.Thumbnail != "" || pb.Queue[0].SourceURL != "" {
		t.Fatal("group playback response must contain metadata only")
	}
	// Recovering blocks actions with 409.
	if err := s.SetRecovering(ctx, -100, "transport lost"); err != nil {
		t.Fatal(err)
	}
	cur, _ := s.Snapshot(ctx, snap.ID, 1, nil)
	if cur.State != "recovering" {
		t.Fatal("want recovering state")
	}
	if re := actErr(t, s, snap.ID, 1, cur.Revision, "g3", "pause", `{}`); re.Code != "room_recovering" {
		t.Fatalf("want room_recovering, got %s", re.Code)
	}
	// publish_playback recovers to active.
	if err := s.PublishPlayback(ctx, -100, Playback{Status: "idle", Queue: []Track{}}); err != nil {
		t.Fatal(err)
	}
	cur, _ = s.Snapshot(ctx, snap.ID, 1, nil)
	if cur.State != "active" {
		t.Fatal("publish_playback must reactivate")
	}
	// New call replaces the room.
	replaced, err := s.EnsureGroup(ctx, -100, 56, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.ID == snap.ID {
		t.Fatal("call replacement must create a new room")
	}
	if err := s.EndGroup(-100, "call ended"); err != nil {
		t.Fatal(err)
	}
}

func TestTimelineRolloverAndExpiry(t *testing.T) {
	d := 60.0
	pb := Playback{
		Track:  &Track{ID: "a", Title: "A", SourceURL: "https://youtu.be/dQw4w9WgXcQ", Duration: &d},
		Status: "playing", PositionSeconds: 50, ServerTime: 1000,
		Queue: []Track{{ID: "b", Title: "B", SourceURL: "https://youtu.be/dQw4w9WgXcQ", Duration: &d}},
	}
	out := Timeline(pb, 1030) // 80s in: A done, B at 20s
	if out.Track == nil || out.Track.ID != "b" || out.PositionSeconds != 20 {
		t.Fatalf("rollover wrong %+v", out)
	}
	out = Timeline(pb, 1200) // everything finished
	if out.Track != nil || out.Status != "idle" {
		t.Fatalf("drain wrong %+v", out)
	}

	s := testService(t, Hooks{})
	snap, _ := s.CreatePersonal(context.Background(), 1, nil, 300)
	// Force expiry by moving the service clock.
	base := s.now
	s.now = func() time.Time { return base().Add(301 * time.Second) }
	s.ExpireDue()
	if _, err := s.Snapshot(context.Background(), snap.ID, 1, nil); err == nil || err.(*Error).Status != 410 {
		t.Fatalf("expired room want 410, got %v", err)
	}
}

func signInitData(t *testing.T, botToken string, values map[string]string) string {
	t.Helper()
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := []string{}
	for _, k := range keys {
		lines = append(lines, k+"="+values[k])
	}
	secretMac := hmac.New(sha256.New, []byte("WebAppData"))
	secretMac.Write([]byte(botToken))
	mac := hmac.New(sha256.New, secretMac.Sum(nil))
	mac.Write([]byte(strings.Join(lines, "\n")))
	values["hash"] = hex.EncodeToString(mac.Sum(nil))
	q := url.Values{}
	for k, v := range values {
		q.Set(k, v)
	}
	return q.Encode()
}

func TestInitDataAuth(t *testing.T) {
	now := float64(time.Now().Unix())
	good := signInitData(t, "123:token", map[string]string{
		"auth_date":   fmt.Sprint(int64(now)),
		"user":        `{"id":42,"first_name":"Asha"}`,
		"start_param": "room123",
	})
	got, err := ValidateInitData(good, "123:token", now)
	if err != nil {
		t.Fatal(err)
	}
	if got.User.ID != 42 || got.StartParam == nil || *got.StartParam != "room123" {
		t.Fatalf("bad initData parse %+v", got)
	}
	// Forged signature (wrong token) rejected.
	if _, err := ValidateInitData(good, "999:other", now); err == nil {
		t.Fatal("forged initData accepted")
	}
	// Expired (>300s) rejected even with a valid signature.
	old := signInitData(t, "123:token", map[string]string{
		"auth_date": fmt.Sprint(int64(now) - 301),
		"user":      `{"id":42}`,
	})
	if _, err := ValidateInitData(old, "123:token", now); err == nil {
		t.Fatal("expired initData accepted")
	}
	// Tampered user rejected.
	tampered := strings.Replace(good, "42", "43", 1)
	if _, err := ValidateInitData(tampered, "123:token", now); err == nil {
		t.Fatal("tampered initData accepted")
	}
}

func TestSessionsTicketsCallbacksPresence(t *testing.T) {
	s := testService(t, Hooks{})
	token, expiry, err := s.CreateSession(User{ID: 7, FirstName: "G"})
	if err != nil {
		t.Fatal(err)
	}
	hash, user, _, ok := s.Session(token)
	if !ok || user.ID != 7 {
		t.Fatal("session resolve failed")
	}
	if _, _, _, ok := s.Session("bogus"); ok {
		t.Fatal("bogus session accepted")
	}
	ticket, err := s.CreateTicket(hash, "room1", expiry)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := s.ConsumeTicket(ticket, "other-room"); ok {
		t.Fatal("ticket accepted for wrong room")
	}
	u, _, _, ok := s.ConsumeTicket(ticket, "room1")
	if !ok || u.ID != 7 {
		t.Fatal("ticket consume failed")
	}
	if _, _, _, ok := s.ConsumeTicket(ticket, "room1"); ok {
		t.Fatal("ticket replay accepted")
	}

	// Callback result idempotency (first wins).
	cb, err := s.CreateCallback(7, "activate_room", json.RawMessage(`{"duration":7200}`))
	if err != nil {
		t.Fatal(err)
	}
	if len("p:"+cb) > 64 {
		t.Fatal("callback_data over 64 bytes")
	}
	first, _ := s.SaveCallbackResult(cb, json.RawMessage(`{"room_id":"a"}`))
	second, _ := s.SaveCallbackResult(cb, json.RawMessage(`{"room_id":"b"}`))
	if string(first) != string(second) || !strings.Contains(string(first), `"a"`) {
		t.Fatalf("callback result not idempotent %s vs %s", first, second)
	}

	// Presence anti-cheat.
	tr := NewPresenceTracker()
	t0 := time.Now()
	tr.Join("r", 7, t0)
	seq := int64(1)
	if tr.Move("r", 7, 1, 0, 0, &seq, t0.Add(50*time.Millisecond)) {
		t.Fatal("move faster than 95ms accepted")
	}
	if !tr.Move("r", 7, 1, 0, 0, &seq, t0.Add(200*time.Millisecond)) {
		t.Fatal("legal move rejected")
	}
	if tr.Move("r", 7, 2, 0, 0, &seq, t0.Add(400*time.Millisecond)) {
		t.Fatal("non-monotonic seq accepted")
	}
	seq2 := int64(2)
	if tr.Move("r", 7, 100, 0, 0, &seq2, t0.Add(400*time.Millisecond)) {
		t.Fatal("teleport (speed > 25 u/s) accepted")
	}
	if tr.Move("r", 7, 2000, 0, 0, &seq2, t0.Add(time.Second)) {
		t.Fatal("out-of-bounds move accepted")
	}
}

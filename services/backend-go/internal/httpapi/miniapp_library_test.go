package httpapi

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/listenroom"
	"parlay/backend-go/internal/room"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

func libraryTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := listenroom.New(st, listenroom.Hooks{
		Search: func(ctx context.Context, query string) ([]listenroom.Track, error) {
			d := 180.0
			return []listenroom.Track{{ID: "youtube:dQw4w9WgXcQ", Title: "Song " + query,
				SourceURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ", Duration: &d}}, nil
		},
	})
	srv := New(uds.NewServer(filepath.Join(dir, "sock")),
		room.NewManager(st, 20), library.NewIndex(), "")
	if err := srv.EnableListenRoom(svc, gatewayTestToken,
		[]string{"https://mini.example.com"}, svcSearch(svc), nil); err != nil {
		t.Fatal(err)
	}
	srv.EnableMiniAppLibrary(st)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestMiniAppFavoritesRecentSleep(t *testing.T) {
	ts := libraryTestServer(t)
	token := gwAuth(t, ts.URL, 42)

	// Favorites add/dedupe/remove.
	status, out := gwDo(t, "POST", ts.URL+"/api/favorites", token,
		`{"track":{"id":"deezer:1","title":"One","artist":"A","source":"deezer"},"favorite":true}`)
	if status != 200 || len(out["favorites"].([]any)) != 1 {
		t.Fatalf("fav add: %d %v", status, out)
	}
	_, out = gwDo(t, "POST", ts.URL+"/api/favorites", token,
		`{"track":{"id":"deezer:1","title":"One","artist":"A"},"favorite":true}`)
	if len(out["favorites"].([]any)) != 1 {
		t.Fatalf("fav dedupe: %v", out)
	}
	_, out = gwDo(t, "POST", ts.URL+"/api/favorites", token,
		`{"track":{"id":"deezer:1","title":"One"},"favorite":false}`)
	if len(out["favorites"].([]any)) != 0 {
		t.Fatalf("fav remove: %v", out)
	}
	// Invalid track refused.
	if status, _ := gwDo(t, "POST", ts.URL+"/api/favorites", token,
		`{"track":{"id":"","title":""},"favorite":true}`); status != 400 {
		t.Fatalf("invalid fav status %d", status)
	}

	// Recent: newest first, deduped.
	gwDo(t, "POST", ts.URL+"/api/recent", token, `{"track":{"id":"a","title":"A"}}`)
	gwDo(t, "POST", ts.URL+"/api/recent", token, `{"track":{"id":"b","title":"B"}}`)
	_, out = gwDo(t, "POST", ts.URL+"/api/recent", token, `{"track":{"id":"a","title":"A"}}`)
	recent := out["recent"].([]any)
	if len(recent) != 2 || recent[0].(map[string]any)["id"] != "a" {
		t.Fatalf("recent order/dedupe: %v", recent)
	}

	// Sleep: needs a real room the user is in.
	_, roomOut := gwDo(t, "POST", ts.URL+"/api/rooms", token, `{"duration":7200}`)
	roomID, _ := roomOut["id"].(string)
	if roomID == "" {
		t.Fatalf("create room: %v", roomOut)
	}
	status, out = gwDo(t, "POST", ts.URL+"/api/sleep", token,
		`{"room_id":"`+roomID+`","minutes":30}`)
	if status != 200 || out["sleep"] == nil {
		t.Fatalf("sleep set: %d %v", status, out)
	}
	deadline := int64(out["sleep"].(map[string]any)["deadline_unix"].(float64))
	if deadline < time.Now().Add(29*time.Minute).Unix() {
		t.Fatalf("sleep deadline too soon: %d", deadline)
	}
	_, out = gwDo(t, "GET", ts.URL+"/api/sleep?room_id="+roomID, token, "")
	if out["sleep"] == nil {
		t.Fatal("sleep get must return the timer")
	}
	_, out = gwDo(t, "POST", ts.URL+"/api/sleep", token,
		`{"room_id":"`+roomID+`","minutes":0}`)
	if out["sleep"] != nil {
		t.Fatalf("sleep cancel: %v", out)
	}
	// Foreign room refused.
	if status, _ := gwDo(t, "POST", ts.URL+"/api/sleep", token,
		`{"room_id":"nope","minutes":5}`); status == 200 {
		t.Fatal("sleep for unknown room must fail")
	}
	// Unauthenticated refused.
	if status, _ := gwDo(t, "GET", ts.URL+"/api/favorites", "", ""); status != 401 {
		t.Fatalf("unauth favorites status %d", status)
	}
}

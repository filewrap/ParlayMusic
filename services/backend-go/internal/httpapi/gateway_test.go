package httpapi

// Gateway end-to-end (step 4): initData auth -> create room ->
// second user joins -> action -> search -> WS ticket -> WS
// snapshot/presence/move broadcast. Forged initData and foreign
// Origin are rejected.

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/listenroom"
	"parlay/backend-go/internal/room"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

const gatewayTestToken = "123:test-bot-token"

func signTestInitData(userID int64, startParam string) string {
	values := map[string]string{
		"auth_date": fmt.Sprint(time.Now().Unix()),
		"user":      fmt.Sprintf(`{"id":%d,"first_name":"U%d"}`, userID, userID),
	}
	if startParam != "" {
		values["start_param"] = startParam
	}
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
	secretMac.Write([]byte(gatewayTestToken))
	mac := hmac.New(sha256.New, secretMac.Sum(nil))
	mac.Write([]byte(strings.Join(lines, "\n")))
	values["hash"] = hex.EncodeToString(mac.Sum(nil))
	q := url.Values{}
	for k, v := range values {
		q.Set(k, v)
	}
	return q.Encode()
}

func gatewayTestServer(t *testing.T) (*httptest.Server, *listenroom.Service) {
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
	dispatch := uds.NewServer(filepath.Join(dir, "sock"))
	srv := New(dispatch, room.NewManager(st, 20), library.NewIndex(), "")
	if err := srv.EnableListenRoom(svc, gatewayTestToken, []string{"https://mini.example.com"}, svcSearch(svc), nil); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, svc
}

func svcSearch(svc *listenroom.Service) func(ctx context.Context, query string) ([]listenroom.Track, error) {
	// Same fake the service hook uses; gateway search is a
	// separate injection point in production (roomSearch).
	return func(ctx context.Context, query string) ([]listenroom.Track, error) {
		d := 180.0
		return []listenroom.Track{{ID: "youtube:dQw4w9WgXcQ", Title: "Song " + query,
			SourceURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ", Duration: &d}}, nil
	}
}

func gwDo(t *testing.T, method, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://mini.example.com")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func gwAuth(t *testing.T, base string, userID int64) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"init_data": signTestInitData(userID, "")})
	status, out := gwDo(t, "POST", base+"/api/auth", "", string(body))
	if status != 200 {
		t.Fatalf("auth status %d: %v", status, out)
	}
	return out["token"].(string)
}

func TestGatewayRoomsEndToEnd(t *testing.T) {
	ts, _ := gatewayTestServer(t)

	// Forged initData rejected.
	body, _ := json.Marshal(map[string]string{"init_data": "auth_date=1&user=%7B%22id%22%3A1%7D&hash=" + strings.Repeat("0", 64)})
	if status, _ := gwDo(t, "POST", ts.URL+"/api/auth", "", string(body)); status != 401 {
		t.Fatalf("forged initData status %d, want 401", status)
	}
	// No bearer -> 401.
	if status, _ := gwDo(t, "GET", ts.URL+"/api/rooms", "", ""); status != 401 {
		t.Fatalf("unauthenticated status %d, want 401", status)
	}

	owner := gwAuth(t, ts.URL, 1)
	guest := gwAuth(t, ts.URL, 2)

	status, created := gwDo(t, "POST", ts.URL+"/api/rooms", owner, `{"duration":7200}`)
	if status != 200 {
		t.Fatalf("create status %d: %v", status, created)
	}
	roomID := created["id"].(string)

	// Guest joins (capacity 2 default), owner unlocks queue.
	status, joined := gwDo(t, "POST", ts.URL+"/api/rooms/"+roomID+"/join", guest, `{}`)
	if status != 200 {
		t.Fatalf("join status %d: %v", status, joined)
	}
	rev := int64(created["revision"].(float64)) + 1 // join bumped
	status, out := gwDo(t, "POST", ts.URL+"/api/rooms/"+roomID+"/actions", owner,
		fmt.Sprintf(`{"action_id":"s1","expected_revision":%d,"action":"settings","payload":{"owner_lock":false,"queue_all":true,"capacity":5}}`, rev))
	if status != 200 {
		t.Fatalf("settings status %d: %v", status, out)
	}
	rev = int64(out["revision"].(float64))

	// Search + guest queue_add.
	status, found := gwDo(t, "GET", ts.URL+"/api/search?q=hello", guest, "")
	if status != 200 || len(found["tracks"].([]any)) != 1 {
		t.Fatalf("search status %d: %v", status, found)
	}
	status, out = gwDo(t, "POST", ts.URL+"/api/rooms/"+roomID+"/actions", guest,
		fmt.Sprintf(`{"action_id":"q1","expected_revision":%d,"action":"queue_add","payload":{"query":"hello"}}`, rev))
	if status != 200 {
		t.Fatalf("queue_add status %d: %v", status, out)
	}
	rev = int64(out["revision"].(float64))

	// Rooms list + ML picks placeholder + compass 501.
	status, list := gwDo(t, "GET", ts.URL+"/api/rooms", guest, "")
	if status != 200 || len(list["rooms"].([]any)) != 1 {
		t.Fatalf("list status %d: %v", status, list)
	}
	status, picks := gwDo(t, "GET", ts.URL+"/api/ml/picks", guest, "")
	if status != 200 || picks["status"] != "not_configured" {
		t.Fatalf("ml picks status %d: %v", status, picks)
	}
	if status, _ := gwDo(t, "GET", ts.URL+"/api/compass", guest, ""); status != 501 {
		t.Fatalf("compass status %d, want 501", status)
	}

	// WS: ticket, connect, initial snapshot, move, action broadcast.
	status, ticketOut := gwDo(t, "POST", ts.URL+"/api/ws-ticket", guest,
		fmt.Sprintf(`{"room_id":%q}`, roomID))
	if status != 200 {
		t.Fatalf("ticket status %d: %v", status, ticketOut)
	}
	ws := wsDial(t, ts.URL, roomID, ticketOut["ticket"].(string), "https://mini.example.com")
	defer ws.Close()
	first := wsReadJSON(t, ws)
	if first["type"] != "snapshot" {
		t.Fatalf("first WS frame %v, want snapshot", first)
	}
	// Presence frame follows.
	second := wsReadJSON(t, ws)
	if second["type"] != "presence" {
		t.Fatalf("second WS frame %v, want presence", second)
	}
	// Move (after 95ms anti-cheat window from join).
	time.Sleep(120 * time.Millisecond)
	wsWriteText(t, ws, `{"type":"move","x":1,"z":0.5,"rotation":0,"seq":1}`)
	presence := wsReadJSON(t, ws)
	if presence["type"] != "presence" {
		t.Fatalf("move broadcast %v, want presence", presence)
	}
	// Owner pause broadcasts a snapshot to the guest socket.
	status, out = gwDo(t, "POST", ts.URL+"/api/rooms/"+roomID+"/actions", owner,
		fmt.Sprintf(`{"action_id":"p1","expected_revision":%d,"action":"pause","payload":{}}`, rev))
	if status != 200 {
		t.Fatalf("pause status %d: %v", status, out)
	}
	broadcast := wsReadJSON(t, ws)
	if broadcast["type"] != "snapshot" {
		t.Fatalf("action broadcast %v, want snapshot", broadcast)
	}
	snap := broadcast["snapshot"].(map[string]any)
	if snap["playback"].(map[string]any)["status"] != "paused" {
		t.Fatalf("broadcast playback not paused: %v", snap["playback"])
	}

	// Ticket replay + foreign origin rejected at upgrade.
	if resp := wsDialRaw(t, ts.URL, roomID, ticketOut["ticket"].(string), "https://mini.example.com"); !strings.Contains(resp, "403") {
		t.Fatalf("ticket replay want 403, got %q", resp)
	}
	status, ticket2 := gwDo(t, "POST", ts.URL+"/api/ws-ticket", guest, fmt.Sprintf(`{"room_id":%q}`, roomID))
	if status != 200 {
		t.Fatal("second ticket failed")
	}
	if resp := wsDialRaw(t, ts.URL, roomID, ticket2["ticket"].(string), "https://evil.example.com"); !strings.Contains(resp, "403") {
		t.Fatalf("foreign origin want 403, got %q", resp)
	}
}

// --- minimal WS client for tests -------------------------------------------

type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func (c *wsClient) Close() { c.conn.Close() }

func wsDialRaw(t *testing.T, base, roomID, ticket, origin string) string {
	t.Helper()
	host := strings.TrimPrefix(base, "http://")
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(conn, "GET /api/rooms/%s/ws?ticket=%s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nOrigin: %s\r\n\r\n",
		roomID, ticket, host, key, origin)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return line
}

func wsDial(t *testing.T, base, roomID, ticket, origin string) *wsClient {
	t.Helper()
	host := strings.TrimPrefix(base, "http://")
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(conn, "GET /api/rooms/%s/ws?ticket=%s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nOrigin: %s\r\n\r\n",
		roomID, ticket, host, key, origin)
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("ws upgrade: %q %v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	return &wsClient{conn: conn, br: br}
}

func wsReadJSON(t *testing.T, c *wsClient) map[string]any {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		head := make([]byte, 2)
		if _, err := io.ReadFull(c.br, head); err != nil {
			t.Fatalf("ws read: %v", err)
		}
		opcode := head[0] & 0x0F
		length := uint64(head[1] & 0x7F)
		if length == 126 {
			b := make([]byte, 2)
			_, _ = io.ReadFull(c.br, b)
			length = uint64(binary.BigEndian.Uint16(b))
		} else if length == 127 {
			b := make([]byte, 8)
			_, _ = io.ReadFull(c.br, b)
			length = binary.BigEndian.Uint64(b)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			t.Fatalf("ws payload: %v", err)
		}
		if opcode == 0x8 {
			t.Fatalf("ws closed by server: %v", payload)
		}
		if opcode != 0x1 {
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(payload, &out); err != nil {
			t.Fatalf("ws json: %v (%s)", err, payload)
		}
		return out
	}
}

func wsWriteText(t *testing.T, c *wsClient, text string) {
	t.Helper()
	payload := []byte(text)
	mask := []byte{1, 2, 3, 4}
	frame := []byte{0x81}
	if len(payload) < 126 {
		frame = append(frame, 0x80|byte(len(payload)))
	} else {
		frame = append(frame, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
	}
	frame = append(frame, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	if _, err := c.conn.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// Step 6 merge: /api/ml/picks serves MLHooks picks when wired and
// stays honest not_configured when nil.
type fakeMLHooks struct{ userID int64 }

func (f *fakeMLHooks) Picks(_ context.Context, userID int64) (any, error) {
	f.userID = userID
	return []map[string]any{{"id": "youtube:abc", "title": "Song"}}, nil
}

func TestMLPicksWiredAndNil(t *testing.T) {
	user := listenroom.User{ID: 42}
	// Nil hooks: not_configured, empty.
	rec := httptest.NewRecorder()
	(&gatewayState{}).handleMLPicks(rec, httptest.NewRequest("GET", "/api/ml/picks", nil), "", user, 0)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil ||
		out["status"] != "not_configured" {
		t.Fatalf("nil hooks: %v %s", err, rec.Body.String())
	}
	// Wired hooks: picks + ok, user id forwarded.
	hooks := &fakeMLHooks{}
	rec = httptest.NewRecorder()
	(&gatewayState{ml: hooks}).handleMLPicks(rec,
		httptest.NewRequest("GET", "/api/ml/picks", nil), "", user, 0)
	out = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil ||
		out["status"] != "ok" || hooks.userID != 42 ||
		len(out["recommendations"].([]any)) != 1 {
		t.Fatalf("wired hooks: %v %s", err, rec.Body.String())
	}
}

package httpapi

// Listen-room gateway (step 4): Parlay rooms/gateway.py ported
// onto internal/httpapi — initData auth, bearer sessions, room
// join/snapshot/actions, search, WS tickets + presence WS, and
// the Compass endpoints (wired to the step-5 compass broker via
// CompassHooks at the step 4 merge; nil hooks still answer 501).
// /api/ml/picks is wired at the step 6 merge to ml.recommend via
// MLHooks (nil hooks still answer not_configured, never faked).
// This closes the package-doc AUTH GAP for the room
// surface: every /api/* route here is initData-authenticated.
// The legacy /api/v1 chat-scoped endpoints keep their documented
// loopback/reverse-proxy posture until the Mini App's 2D player
// moves fully onto room snapshots.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/listenroom"
	"parlay/backend-go/internal/store"
)

const gatewayMaxBody = 65536

// CompassHooks is the step-5 Compass surface behind the gateway
// endpoints. Nil = not configured (501, as Parlay without compass).
// MLHooks is the step-6 Parlay-ML surface behind /api/ml/picks.
// Nil = not configured (200 + status not_configured, as before).
type MLHooks interface {
	Picks(ctx context.Context, userID int64) (any, error)
}

type CompassHooks interface {
	Recommend(ctx context.Context, userID int64) (any, error)
	SetPreferences(ctx context.Context, userID int64, enabled bool, count int, quietStart, quietEnd *int, timezone string) error
	Feedback(ctx context.Context, userID int64, trackID string, positive bool, eventID string) (bool, error)
	Reset(ctx context.Context, userID int64) error
	Delete(ctx context.Context, userID int64) error
}

type gatewayState struct {
	svc      *listenroom.Service
	botToken string
	origins  map[string]bool // empty = same-origin only
	search   func(ctx context.Context, query string) ([]listenroom.Track, error)
	compass  CompassHooks
	ml       MLHooks
	// Mini App library (port group C items 22/23): per-user
	// favorites/recent/sleep persisted in the store; nil until
	// EnableMiniAppLibrary wires it (handlers answer 501).
	libraryStore *store.Store
	sleepMu      sync.Mutex
	sleepTimers  map[string]*time.Timer
	presence     *listenroom.PresenceTracker
	limitsMu     sync.Mutex
	limits       map[string][]time.Time
	socketsMu    sync.Mutex
	sockets      map[string]map[*gatewaySocket]struct{}
}

type gatewaySocket struct {
	roomID      string
	userID      int64
	sessionHash string
	expiresAt   float64
	outbound    chan []byte
	done        chan struct{}
	once        sync.Once
	ws          *wsConn
}

func (gs *gatewaySocket) enqueue(msg []byte) bool {
	select {
	case gs.outbound <- msg:
		return true
	default:
		return false
	}
}

func (gs *gatewaySocket) shutdown(code int, reason string) {
	gs.once.Do(func() {
		close(gs.done)
		if gs.ws != nil {
			gs.ws.close(code, reason)
		}
	})
}

// EnableListenRoom registers the authenticated gateway routes.
// origins are exact HTTPS origins (loopback http allowed); empty
// means same-origin only. botToken empty disables auth (503) —
// rooms never run unauthenticated.
func (s *Server) EnableListenRoom(svc *listenroom.Service, botToken string, origins []string, search func(ctx context.Context, query string) ([]listenroom.Track, error), compass CompassHooks) error {
	validated, err := validatedOrigins(origins)
	if err != nil {
		return err
	}
	g := &gatewayState{
		svc: svc, botToken: botToken, origins: validated,
		search: search, compass: compass,
		presence: listenroom.NewPresenceTracker(),
		limits:   map[string][]time.Time{},
		sockets:  map[string]map[*gatewaySocket]struct{}{},
	}
	s.gateway = g
	mux := s.mux
	mux.HandleFunc("POST /api/auth", g.cors(g.handleAuth))
	mux.HandleFunc("POST /api/rooms", g.cors(g.authed(g.handleCreateRoom)))
	mux.HandleFunc("GET /api/rooms", g.cors(g.authed(g.handleListRooms)))
	mux.HandleFunc("POST /api/rooms/{id}/join", g.cors(g.authed(g.handleJoin)))
	mux.HandleFunc("GET /api/rooms/{id}", g.cors(g.authed(g.handleSnapshot)))
	mux.HandleFunc("POST /api/rooms/{id}/actions", g.cors(g.authed(g.handleAction)))
	mux.HandleFunc("GET /api/search", g.cors(g.authed(g.handleSearch)))
	mux.HandleFunc("POST /api/ws-ticket", g.cors(g.authed(g.handleTicket)))
	mux.HandleFunc("GET /api/compass", g.cors(g.authed(g.handleCompass)))
	mux.HandleFunc("POST /api/compass/preferences", g.cors(g.authed(g.handleCompassPreferences)))
	mux.HandleFunc("POST /api/compass/feedback", g.cors(g.authed(g.handleCompassFeedback)))
	mux.HandleFunc("POST /api/compass/reset", g.cors(g.authed(g.handleCompassReset)))
	mux.HandleFunc("POST /api/compass/delete", g.cors(g.authed(g.handleCompassDelete)))
	mux.HandleFunc("DELETE /api/compass", g.cors(g.authed(g.handleCompassDelete)))
	mux.HandleFunc("GET /api/ml/picks", g.cors(g.authed(g.handleMLPicks)))
	// Discovery rails + album page + genre browse (items 22/24) and
	// favorites/recent/sleep (item 23).
	mux.HandleFunc("GET /api/discovery", g.cors(g.authed(g.handleDiscovery)))
	mux.HandleFunc("GET /api/collections/{kind}/{id}", g.cors(g.authed(g.handleCollection)))
	mux.HandleFunc("GET /api/genres", g.cors(g.authed(g.handleGenres)))
	mux.HandleFunc("GET /api/genres/{id}/tracks", g.cors(g.authed(g.handleGenreTracks)))
	mux.HandleFunc("GET /api/favorites", g.cors(g.authed(g.handleFavoritesList)))
	mux.HandleFunc("POST /api/favorites", g.cors(g.authed(g.handleFavoriteToggle)))
	mux.HandleFunc("GET /api/recent", g.cors(g.authed(g.handleRecentList)))
	mux.HandleFunc("POST /api/recent", g.cors(g.authed(g.handleRecentAdd)))
	mux.HandleFunc("GET /api/sleep", g.cors(g.authed(g.handleSleepGet)))
	mux.HandleFunc("POST /api/sleep", g.cors(g.authed(g.handleSleepSet)))
	mux.HandleFunc("POST /api/chat/{op}", g.cors(g.authed(g.handleMiniAppChat))) // TODO1-D MiniApp chat
	mux.HandleFunc("GET /api/rooms/{id}/ws", g.handleWS)
	mux.HandleFunc("OPTIONS /api/{rest...}", g.cors(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	return nil
}

func validatedOrigins(values []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, value := range values {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("allowed_origins must be explicit HTTP(S) origins: %q", value)
		}
		local := parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "::1"
		if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("allowed_origins must be origins without paths: %q", value)
		}
		if parsed.Scheme != "https" && !(parsed.Scheme == "http" && local) {
			return nil, fmt.Errorf("allowed_origins must use HTTPS except for loopback development: %q", value)
		}
		out[parsed.Scheme+"://"+parsed.Host] = true
	}
	return out, nil
}

// originAllowed: exact allowlist match, or (no allowlist) the
// Origin host equals the request host (same-origin serving).
func (g *gatewayState) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return len(g.origins) == 0
	}
	if len(g.origins) > 0 {
		return g.origins[origin]
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host == r.Host
}

func (g *gatewayState) cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && g.originAllowed(r) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Vary", "Origin")
		}
		next(w, r)
	}
}

func gatewayError(w http.ResponseWriter, status int, code, message string, snap *listenroom.Snapshot) {
	errObj := map[string]any{"code": code, "message": message}
	if snap != nil {
		errObj["snapshot"] = snap
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

func writeRoomError(w http.ResponseWriter, err error) {
	var re *listenroom.Error
	if errors.As(err, &re) {
		gatewayError(w, re.Status, re.Code, re.Message, re.Snapshot)
		return
	}
	gatewayError(w, http.StatusInternalServerError, "internal", err.Error(), nil)
}

func (g *gatewayState) rate(key string, maximum int, window time.Duration) bool {
	g.limitsMu.Lock()
	defer g.limitsMu.Unlock()
	now := time.Now()
	bucket := g.limits[key]
	kept := bucket[:0]
	for _, at := range bucket {
		if at.After(now.Add(-window)) {
			kept = append(kept, at)
		}
	}
	if len(kept) >= maximum {
		g.limits[key] = kept
		return false
	}
	g.limits[key] = append(kept, now)
	return true
}

func clientHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func readBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gatewayMaxBody))
	if err != nil {
		gatewayError(w, http.StatusRequestEntityTooLarge, "body_too_large", "Request body is too large", nil)
		return false
	}
	if len(body) == 0 {
		body = []byte(`{}`)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		gatewayError(w, http.StatusBadRequest, "invalid_body", "Request body must be a JSON object", nil)
		return false
	}
	return true
}

type authedHandler func(w http.ResponseWriter, r *http.Request, sessionHash string, user listenroom.User, expiresAt float64)

func (g *gatewayState) authed(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if g.svc == nil || g.botToken == "" {
			gatewayError(w, http.StatusServiceUnavailable, "gateway_not_configured", "Rooms gateway is not configured (BOT_TOKEN missing)", nil)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			gatewayError(w, http.StatusUnauthorized, "unauthorized", "Bearer token required", nil)
			return
		}
		hash, user, expiry, ok := g.svc.Session(strings.TrimPrefix(auth, "Bearer "))
		if !ok {
			gatewayError(w, http.StatusUnauthorized, "session_expired", "Session expired", nil)
			return
		}
		next(w, r, hash, user, expiry)
	}
}

func (g *gatewayState) handleAuth(w http.ResponseWriter, r *http.Request) {
	if g.svc == nil || g.botToken == "" {
		gatewayError(w, http.StatusServiceUnavailable, "gateway_not_configured", "Rooms gateway is not configured (BOT_TOKEN missing)", nil)
		return
	}
	if !g.rate("auth-ip:"+clientHost(r), 20, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	var body struct {
		InitData string `json:"init_data"`
	}
	if !readBody(w, r, &body) {
		return
	}
	result, err := listenroom.ValidateInitData(body.InitData, g.botToken, float64(time.Now().UnixNano())/1e9)
	if err != nil {
		gatewayError(w, http.StatusUnauthorized, "invalid_init_data", err.Error(), nil)
		return
	}
	if !g.rate("auth-user:"+strconv.FormatInt(result.User.ID, 10), 10, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	token, expiry, err := g.svc.CreateSession(result.User)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "expires_at": expiry, "user": result.User, "start_param": result.StartParam,
	})
}

func (g *gatewayState) handleCreateRoom(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	var body struct {
		Duration  int    `json:"duration"`
		InvitedID *int64 `json:"invited_id"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Duration == 0 {
		body.Duration = 7200
	}
	snap, err := g.svc.CreatePersonal(r.Context(), user.ID, body.InvitedID, body.Duration)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (g *gatewayState) handleListRooms(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	rooms, err := g.svc.ListForUser(r.Context(), user.ID)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rooms": rooms})
}

func (g *gatewayState) handleJoin(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	roomID := r.PathValue("id")
	if !g.rate("join-ip:"+clientHost(r)+":"+roomID, 30, time.Minute) ||
		!g.rate(fmt.Sprintf("join-user:%d:%s", user.ID, roomID), 10, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if len(body.Password) > 128 {
		gatewayError(w, http.StatusBadRequest, "invalid_password", "password must be at most 128 characters", nil)
		return
	}
	snap, err := g.svc.Join(r.Context(), roomID, user, body.Password, nil)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (g *gatewayState) handleSnapshot(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	snap, err := g.svc.Snapshot(r.Context(), r.PathValue("id"), user.ID, nil)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (g *gatewayState) handleAction(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	var body struct {
		ActionID         string          `json:"action_id"`
		ExpectedRevision int64           `json:"expected_revision"`
		Action           string          `json:"action"`
		Payload          json.RawMessage `json:"payload"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.ExpectedRevision < 0 || len(body.Action) < 1 || len(body.Action) > 64 {
		gatewayError(w, http.StatusBadRequest, "invalid_action", "action and expected_revision are required", nil)
		return
	}
	result, err := g.svc.Action(r.Context(), r.PathValue("id"), user.ID, body.ActionID, body.ExpectedRevision, body.Action, body.Payload, nil)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (g *gatewayState) handleSearch(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.rate("search:"+strconv.FormatInt(user.ID, 10), 30, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	q := r.URL.Query().Get("q")
	if len(q) < 1 || len(q) > 500 {
		gatewayError(w, http.StatusBadRequest, "invalid_query", "q is required", nil)
		return
	}
	if g.search == nil {
		gatewayError(w, http.StatusNotImplemented, "search_unsupported", "Media search is not configured", nil)
		return
	}
	tracks, err := g.search(r.Context(), q)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "search_failed", err.Error(), nil)
		return
	}
	out := []listenroom.Track{}
	for i, t := range tracks {
		if i >= 25 {
			break
		}
		clean, err := listenroom.CleanTrack(t)
		if err != nil {
			continue
		}
		out = append(out, clean)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tracks": out})
}

func (g *gatewayState) handleTicket(w http.ResponseWriter, r *http.Request, sessionHash string, user listenroom.User, expiry float64) {
	var body struct {
		RoomID string `json:"room_id"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if len(body.RoomID) < 1 || len(body.RoomID) > 128 {
		gatewayError(w, http.StatusBadRequest, "invalid_room", "room_id is required", nil)
		return
	}
	if _, err := g.svc.Snapshot(r.Context(), body.RoomID, user.ID, nil); err != nil {
		writeRoomError(w, err)
		return
	}
	ticket, err := g.svc.CreateTicket(sessionHash, body.RoomID, expiry)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}

// --- Compass / ML picks ---------------------------------------------------

func (g *gatewayState) compassOr501(w http.ResponseWriter) bool {
	if g.compass == nil {
		gatewayError(w, http.StatusNotImplemented, "compass_not_configured", "Compass is not configured", nil)
		return false
	}
	return true
}

func (g *gatewayState) handleCompass(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.compassOr501(w) {
		return
	}
	recs, err := g.compass.Recommend(r.Context(), user.ID)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": recs})
}

// EnableMLPicks wires /api/ml/picks to Parlay-ML (step 6). Call
// after EnableListenRoom; a no-op if the gateway never enabled.
func (s *Server) EnableMLPicks(hooks MLHooks) {
	if s.gateway != nil {
		s.gateway.ml = hooks
	}
}

// handleMLPicks serves Parlay-ML picks (ml.recommend via the
// backend broker, step 6 merge). It deliberately does NOT reuse
// the Compass hook — ML picks are Parlay-ML's surface, and serving
// Compass items under that name would be a false claim. Nil hooks
// (ML not wired) answer empty + not_configured; an ML outage
// answers the broker's error (502 engine_unavailable), never a
// faked empty success.
func (g *gatewayState) handleMLPicks(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if g.ml == nil {
		writeJSON(w, http.StatusOK, map[string]any{"recommendations": []any{}, "status": "not_configured"})
		return
	}
	recs, err := g.ml.Picks(r.Context(), user.ID)
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": recs, "status": "ok"})
}

func (g *gatewayState) handleCompassPreferences(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.compassOr501(w) {
		return
	}
	var body struct {
		Enabled    bool   `json:"enabled"`
		Count      int    `json:"count"`
		QuietStart *int   `json:"quiet_start"`
		QuietEnd   *int   `json:"quiet_end"`
		Timezone   string `json:"timezone"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Count == 0 {
		body.Count = 10
	}
	if body.Count < 1 || body.Count > 10 ||
		(body.QuietStart != nil && (*body.QuietStart < 0 || *body.QuietStart > 23)) ||
		(body.QuietEnd != nil && (*body.QuietEnd < 0 || *body.QuietEnd > 23)) ||
		len(body.Timezone) > 128 {
		gatewayError(w, http.StatusBadRequest, "invalid_preferences", "count 1-10, quiet hours 0-23", nil)
		return
	}
	if body.Timezone == "" {
		body.Timezone = "UTC"
	}
	if err := g.compass.SetPreferences(r.Context(), user.ID, body.Enabled, body.Count, body.QuietStart, body.QuietEnd, body.Timezone); err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (g *gatewayState) handleCompassFeedback(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.compassOr501(w) {
		return
	}
	var body struct {
		TrackID  string `json:"track_id"`
		Positive bool   `json:"positive"`
		EventID  string `json:"event_id"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if len(body.TrackID) < 1 || len(body.TrackID) > 200 || len(body.EventID) < 1 || len(body.EventID) > 200 {
		gatewayError(w, http.StatusBadRequest, "invalid_feedback", "track_id and event_id are required", nil)
		return
	}
	accepted, err := g.compass.Feedback(r.Context(), user.ID, body.TrackID, body.Positive, fmt.Sprintf("%d:%s", user.ID, body.EventID))
	if err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accepted": accepted})
}

func (g *gatewayState) handleCompassReset(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.compassOr501(w) {
		return
	}
	if err := g.compass.Reset(r.Context(), user.ID); err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (g *gatewayState) handleCompassDelete(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.compassOr501(w) {
		return
	}
	if err := g.compass.Delete(r.Context(), user.ID); err != nil {
		writeRoomError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- WebSocket -------------------------------------------------------------

func (g *gatewayState) broadcastPresence(roomID string) {
	msg, _ := json.Marshal(map[string]any{"type": "presence", "players": g.presence.Players(roomID)})
	g.socketsMu.Lock()
	defer g.socketsMu.Unlock()
	for sock := range g.sockets[roomID] {
		if !sock.enqueue(msg) {
			go sock.shutdown(1013, "Slow client")
		}
	}
}

func (g *gatewayState) handleWS(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("id")
	if g.svc == nil || g.botToken == "" || !g.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	user, sessionExpiry, sessionHash, ok := g.svc.ConsumeTicket(r.URL.Query().Get("ticket"), roomID)
	if !ok {
		http.Error(w, "invalid ticket", http.StatusForbidden)
		return
	}
	initial, err := g.svc.Snapshot(r.Context(), roomID, user.ID, nil)
	if err != nil {
		http.Error(w, "room access denied", http.StatusForbidden)
		return
	}
	ws, err := wsAccept(w, r)
	if err != nil {
		log.Printf("httpapi: ws upgrade room %s: %v", roomID, err)
		return
	}
	sock := &gatewaySocket{
		roomID: roomID, userID: user.ID, sessionHash: sessionHash,
		expiresAt: sessionExpiry, outbound: make(chan []byte, 32),
		done: make(chan struct{}), ws: ws,
	}
	g.socketsMu.Lock()
	if g.sockets[roomID] == nil {
		g.sockets[roomID] = map[*gatewaySocket]struct{}{}
	}
	g.sockets[roomID][sock] = struct{}{}
	g.socketsMu.Unlock()
	g.presence.Join(roomID, user.ID, time.Now())
	events := g.svc.Subscribe(roomID)
	initialMsg, _ := json.Marshal(map[string]any{"type": "snapshot", "snapshot": initial})
	sock.enqueue(initialMsg)
	g.broadcastPresence(roomID)

	defer func() {
		sock.shutdown(1000, "")
		g.svc.Unsubscribe(roomID, events)
		g.socketsMu.Lock()
		delete(g.sockets[roomID], sock)
		stillPresent := false
		for other := range g.sockets[roomID] {
			if other.userID == user.ID {
				stillPresent = true
			}
		}
		g.socketsMu.Unlock()
		if !stillPresent {
			g.presence.Leave(roomID, user.ID)
		}
		g.broadcastPresence(roomID)
	}()

	// Writer.
	go func() {
		for {
			select {
			case <-sock.done:
				return
			case msg := <-sock.outbound:
				_ = sock.ws.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := sock.ws.writeText(msg); err != nil {
					sock.shutdown(1013, "Slow client")
					return
				}
			}
		}
	}()
	// Reader: move frames only.
	go func() {
		for {
			raw, err := sock.ws.readMessage()
			if err != nil {
				sock.shutdown(1000, "")
				return
			}
			var msg struct {
				Type     string   `json:"type"`
				X        *float64 `json:"x"`
				Z        *float64 `json:"z"`
				Rotation *float64 `json:"rotation"`
				Seq      *int64   `json:"seq"`
			}
			if json.Unmarshal(raw, &msg) != nil || msg.Type != "move" ||
				msg.X == nil || msg.Z == nil || msg.Rotation == nil {
				continue
			}
			if g.presence.Move(roomID, user.ID, *msg.X, *msg.Z, *msg.Rotation, msg.Seq, time.Now()) {
				g.broadcastPresence(roomID)
			}
		}
	}()
	// Monitor: snapshot publications + 250 ms access revalidation
	// (session expiry/revocation or room revocation closes 1008).
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-sock.done:
			return
		case ev := <-events:
			if ev.Type == "disconnect" {
				sock.shutdown(1013, "Slow client")
				return
			}
			current, err := g.svc.Snapshot(context.Background(), roomID, user.ID, nil)
			if err != nil {
				sock.shutdown(1008, "Room access revoked")
				return
			}
			msg, _ := json.Marshal(map[string]any{"type": "snapshot", "snapshot": current})
			if !sock.enqueue(msg) {
				sock.shutdown(1013, "Slow client")
				return
			}
		case <-ticker.C:
			now := float64(time.Now().UnixNano()) / 1e9
			persisted := g.svc.SessionExpiry(sessionHash)
			if now >= minFloat(sock.expiresAt, persisted) {
				sock.shutdown(1008, "Session expired")
				return
			}
			if _, err := g.svc.Snapshot(context.Background(), roomID, user.ID, nil); err != nil {
				sock.shutdown(1008, "Room access revoked")
				return
			}
		}
	}
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

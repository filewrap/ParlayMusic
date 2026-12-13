package httpapi

// Mini App discovery + library (port group C items 22/23/24):
// wavetune discovery rails + album page, ParvatiMusic favorites /
// recently-played / sleep timer, beetube genre browse. Discovery,
// collection and genre data come from the public Deezer API via
// resolver/collections.go; favorites/recent/sleep persist per user
// in the store's miniapp_library bucket. Queueing a discovery
// track goes through the room's existing queue_add search query
// (rooms are YouTube-shaped; the client sends "artist - title").

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"parlay/backend-go/internal/listenroom"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/store"
)

const (
	maxFavorites = 200
	maxRecent    = 50
)

// EnableMiniAppLibrary wires favorites/recent/sleep persistence
// and re-arms sleep timers that were pending across a restart.
// Call after EnableListenRoom; a no-op without a gateway.
func (s *Server) EnableMiniAppLibrary(st *store.Store) {
	if s.gateway == nil || st == nil {
		return
	}
	g := s.gateway
	g.libraryStore = st
	if g.sleepTimers == nil {
		g.sleepTimers = map[string]*time.Timer{}
	}
	entries, err := st.KVList(store.BucketMiniAppLibrary)
	if err != nil {
		return
	}
	for key, raw := range entries {
		if !strings.HasPrefix(key, "sleep:") {
			continue
		}
		var rec sleepRecord
		if json.Unmarshal(raw, &rec) != nil || rec.RoomID == "" {
			continue
		}
		g.armSleepTimer(rec)
	}
}

func (g *gatewayState) libraryOr501(w http.ResponseWriter) bool {
	if g.libraryStore == nil {
		gatewayError(w, http.StatusNotImplemented, "library_not_configured",
			"Mini App library is not configured", nil)
		return false
	}
	return true
}

// --- discovery / collection / genre -----------------------------------

func (g *gatewayState) handleDiscovery(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.rate("discovery:"+strconv.FormatInt(user.ID, 10), 30, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	d, err := resolver.DiscoveryRails(r.Context(), 12)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "discovery_failed", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (g *gatewayState) handleCollection(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.rate("collection:"+strconv.FormatInt(user.ID, 10), 60, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	kind, id := r.PathValue("kind"), r.PathValue("id")
	meta, err := resolver.CollectionMeta(r.Context(), kind, id)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "collection_failed", err.Error(), nil)
		return
	}
	tracks, err := resolver.CollectionTracks(r.Context(), kind, id, 100)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "collection_failed", err.Error(), nil)
		return
	}
	if tracks == nil {
		tracks = []resolver.Track{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"collection": meta, "tracks": tracks})
}

func (g *gatewayState) handleGenres(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	genres, err := resolver.Genres(r.Context())
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "genres_failed", err.Error(), nil)
		return
	}
	if genres == nil {
		genres = []resolver.Genre{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"genres": genres})
}

func (g *gatewayState) handleGenreTracks(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.rate("genre:"+strconv.FormatInt(user.ID, 10), 60, time.Minute) {
		gatewayError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests", nil)
		return
	}
	tracks, err := resolver.GenreTracks(r.Context(), r.PathValue("id"), 30)
	if err != nil {
		gatewayError(w, http.StatusBadGateway, "genre_failed", err.Error(), nil)
		return
	}
	if tracks == nil {
		tracks = []resolver.Track{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tracks": tracks})
}

// --- favorites / recent -------------------------------------------------

// libraryTrack is the stored favorite/recent shape (the Mini App
// Track plus source label). Deezer discovery tracks keep their
// Deezer URL; room tracks keep their YouTube URL.
type libraryTrack struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Artist    string   `json:"artist,omitempty"`
	Thumbnail string   `json:"thumbnail,omitempty"`
	SourceURL string   `json:"source_url,omitempty"`
	YouTubeID string   `json:"youtube_id,omitempty"`
	Duration  *float64 `json:"duration,omitempty"`
	Source    string   `json:"source,omitempty"`
	At        int64    `json:"at"`
}

func cleanLibraryTrack(t libraryTrack) (libraryTrack, bool) {
	t.ID = strings.TrimSpace(t.ID)
	t.Title = strings.TrimSpace(t.Title)
	if t.ID == "" || t.Title == "" || len(t.ID) > 300 || len(t.Title) > 500 {
		return libraryTrack{}, false
	}
	if len(t.Artist) > 300 {
		t.Artist = t.Artist[:300]
	}
	if len(t.Thumbnail) > 2000 || len(t.SourceURL) > 2000 {
		return libraryTrack{}, false
	}
	if t.SourceURL != "" && !strings.HasPrefix(t.SourceURL, "https://") {
		return libraryTrack{}, false
	}
	return t, true
}

func (g *gatewayState) loadLibraryList(key string) []libraryTrack {
	raw, found, err := g.libraryStore.KVGet(store.BucketMiniAppLibrary, key)
	if err != nil || !found {
		return []libraryTrack{}
	}
	var out []libraryTrack
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return []libraryTrack{}
	}
	return out
}

func (g *gatewayState) saveLibraryList(key string, list []libraryTrack) error {
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return g.libraryStore.KVPut(store.BucketMiniAppLibrary, key, raw)
}

// prependDedup puts t at the head, drops older copies of the same
// id, caps the list.
func prependDedup(list []libraryTrack, t libraryTrack, cap int) []libraryTrack {
	out := []libraryTrack{t}
	for _, item := range list {
		if item.ID != t.ID {
			out = append(out, item)
		}
	}
	if len(out) > cap {
		out = out[:cap]
	}
	return out
}

func (g *gatewayState) handleFavoritesList(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"favorites": g.loadLibraryList(fmt.Sprintf("fav:%d", user.ID))})
}

// handleFavoriteToggle: POST {track, favorite:bool} — add or remove.
func (g *gatewayState) handleFavoriteToggle(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	var body struct {
		Track    libraryTrack `json:"track"`
		Favorite bool         `json:"favorite"`
	}
	if !readBody(w, r, &body) {
		return
	}
	track, ok := cleanLibraryTrack(body.Track)
	if !ok {
		gatewayError(w, http.StatusBadRequest, "invalid_track", "track id and title are required", nil)
		return
	}
	key := fmt.Sprintf("fav:%d", user.ID)
	list := g.loadLibraryList(key)
	if body.Favorite {
		track.At = time.Now().Unix()
		list = prependDedup(list, track, maxFavorites)
	} else {
		out := []libraryTrack{}
		for _, item := range list {
			if item.ID != track.ID {
				out = append(out, item)
			}
		}
		list = out
	}
	if err := g.saveLibraryList(key, list); err != nil {
		gatewayError(w, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"favorites": list})
}

func (g *gatewayState) handleRecentList(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"recent": g.loadLibraryList(fmt.Sprintf("recent:%d", user.ID))})
}

// handleRecentAdd: POST {track} — the client reports each track
// that starts playing in its room.
func (g *gatewayState) handleRecentAdd(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	var body struct {
		Track libraryTrack `json:"track"`
	}
	if !readBody(w, r, &body) {
		return
	}
	track, ok := cleanLibraryTrack(body.Track)
	if !ok {
		gatewayError(w, http.StatusBadRequest, "invalid_track", "track id and title are required", nil)
		return
	}
	track.At = time.Now().Unix()
	key := fmt.Sprintf("recent:%d", user.ID)
	list := prependDedup(g.loadLibraryList(key), track, maxRecent)
	if err := g.saveLibraryList(key, list); err != nil {
		gatewayError(w, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recent": list})
}

// --- sleep timer ----------------------------------------------------------

type sleepRecord struct {
	UserID   int64  `json:"user_id"`
	RoomID   string `json:"room_id"`
	Deadline int64  `json:"deadline_unix"`
}

func sleepKey(userID int64, roomID string) string {
	return fmt.Sprintf("sleep:%d:%s", userID, roomID)
}

// armSleepTimer (re)arms one timer. On fire it pauses the room
// through the authoritative action path (fresh revision, one
// stale-revision retry) and clears the record. ParvatiMusic
// auto-closed the VC; a listen room's honest equivalent is pause —
// closing someone else's shared room from a personal timer is not.
func (g *gatewayState) armSleepTimer(rec sleepRecord) {
	key := sleepKey(rec.UserID, rec.RoomID)
	delay := time.Until(time.Unix(rec.Deadline, 0))
	if delay < 0 {
		delay = 0
	}
	g.sleepMu.Lock()
	if g.sleepTimers == nil {
		g.sleepTimers = map[string]*time.Timer{}
	}
	if old := g.sleepTimers[key]; old != nil {
		old.Stop()
	}
	g.sleepTimers[key] = time.AfterFunc(delay, func() {
		g.fireSleepTimer(rec)
	})
	g.sleepMu.Unlock()
}

func (g *gatewayState) fireSleepTimer(rec sleepRecord) {
	key := sleepKey(rec.UserID, rec.RoomID)
	g.sleepMu.Lock()
	delete(g.sleepTimers, key)
	g.sleepMu.Unlock()
	if g.libraryStore != nil {
		_ = g.libraryStore.KVDelete(store.BucketMiniAppLibrary, key)
	}
	if g.svc == nil {
		return
	}
	ctx := context.Background()
	for attempt := 0; attempt < 2; attempt++ {
		snap, err := g.svc.Snapshot(ctx, rec.RoomID, rec.UserID, nil)
		if err != nil {
			return // room gone / access revoked: nothing to pause
		}
		if snap.Playback.Status != "playing" {
			return
		}
		actionID := fmt.Sprintf("sleep-%d-%d", rec.Deadline, attempt)
		_, err = g.svc.Action(ctx, rec.RoomID, rec.UserID, actionID,
			snap.Revision, "pause", json.RawMessage(`{}`), nil)
		if err == nil {
			return
		}
	}
}

func (g *gatewayState) handleSleepGet(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	roomID := r.URL.Query().Get("room_id")
	raw, found, _ := g.libraryStore.KVGet(store.BucketMiniAppLibrary, sleepKey(user.ID, roomID))
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"sleep": nil})
		return
	}
	var rec sleepRecord
	if json.Unmarshal(raw, &rec) != nil {
		writeJSON(w, http.StatusOK, map[string]any{"sleep": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sleep": rec})
}

// handleSleepSet: POST {room_id, minutes} — minutes 0 cancels.
func (g *gatewayState) handleSleepSet(w http.ResponseWriter, r *http.Request, _ string, user listenroom.User, _ float64) {
	if !g.libraryOr501(w) {
		return
	}
	var body struct {
		RoomID  string `json:"room_id"`
		Minutes int    `json:"minutes"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.RoomID == "" || len(body.RoomID) > 128 || body.Minutes < 0 || body.Minutes > 720 {
		gatewayError(w, http.StatusBadRequest, "invalid_sleep",
			"room_id required, minutes 0-720 (0 cancels)", nil)
		return
	}
	// The caller must actually be in the room they are timing.
	if _, err := g.svc.Snapshot(r.Context(), body.RoomID, user.ID, nil); err != nil {
		writeRoomError(w, err)
		return
	}
	key := sleepKey(user.ID, body.RoomID)
	if body.Minutes == 0 {
		g.sleepMu.Lock()
		if t := g.sleepTimers[key]; t != nil {
			t.Stop()
			delete(g.sleepTimers, key)
		}
		g.sleepMu.Unlock()
		_ = g.libraryStore.KVDelete(store.BucketMiniAppLibrary, key)
		writeJSON(w, http.StatusOK, map[string]any{"sleep": nil})
		return
	}
	rec := sleepRecord{UserID: user.ID, RoomID: body.RoomID,
		Deadline: time.Now().Add(time.Duration(body.Minutes) * time.Minute).Unix()}
	raw, _ := json.Marshal(rec)
	if err := g.libraryStore.KVPut(store.BucketMiniAppLibrary, key, raw); err != nil {
		gatewayError(w, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	g.armSleepTimer(rec)
	writeJSON(w, http.StatusOK, map[string]any{"sleep": rec})
}

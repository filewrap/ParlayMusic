package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"parlay/backend-go/internal/model"
	"strings"
)

// A same-host reverse proxy is also loopback, so a loopback check alone
// cannot grant operator privileges. Never trust client-supplied proxy headers.
func legacyOperator(configured string) func(http.HandlerFunc) http.HandlerFunc {
	enabled := strings.TrimSpace(configured) != ""
	want := sha256.Sum256([]byte(configured))
	return func(next http.HandlerFunc) http.HandlerFunc {
		return loopbackOnly(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if !enabled {
				writeError(w, 404, "not_configured", "legacy operator API disabled")
				return
			}
			auth := r.Header.Values("Authorization")
			if len(auth) == 1 {
				scheme, token, ok := strings.Cut(auth[0], " ")
				got := sha256.Sum256([]byte(token))
				if ok && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
					next(w, r)
					return
				}
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="Parlay local operator"`)
			writeError(w, 401, "unauthorized", "operator authorization required")
		})
	}
}

func legacyTrack(t model.Track) map[string]any {
	title := t.Title
	if title == t.StreamURL || strings.Contains(title, "://") || strings.HasPrefix(title, "/") {
		title = "Track"
		if t.IsLive {
			title = "Live stream"
		}
	}
	displayID := t.ID
	if strings.ContainsAny(displayID, "/\\?#@") {
		displayID = ""
	}
	return map[string]any{"id": displayID, "source": t.Source, "title": title, "artist": t.Artist, "album": t.Album, "duration_sec": t.DurationSec, "is_live": t.IsLive}
}

func legacyQueue(items []model.QueueItem) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, v := range items {
		out = append(out, map[string]any{"position": v.Position, "requested_by": v.RequestedBy, "track": legacyTrack(v.Track)})
	}
	return out
}

// Use an explicit projection, not a denylist: new internal model fields
// must not silently become part of an HTTP response.
func writeLegacyResponse(w http.ResponseWriter, data any) {
	m, ok := data.(map[string]any)
	if ok {
		if q, yes := m["queue"].([]model.QueueItem); yes {
			writeJSON(w, 200, map[string]any{"queue": legacyQueue(q)})
			return
		}
		if n, yes := m["now_playing"].(model.NowPlaying); yes {
			var track any
			if n.Track != nil {
				track = legacyTrack(*n.Track)
			}
			reply := map[string]any{"now_playing": map[string]any{
				"chat_id": n.ChatID, "engine": n.Engine, "track": track, "queue": legacyQueue(n.Queue),
				"loop": n.Loop, "loop_count": n.LoopCount, "loop_queue": n.LoopQueue, "paused": n.Paused, "is_paused": n.IsPaused, "is_muted": n.IsMuted,
				"position_sec": n.PositionSec, "shuffle": n.Shuffle, "autoplay": n.Autoplay, "autoplay_enabled": n.AutoplayEnabled, "volume": n.Volume, "speed": n.Speed, "requested_by": n.RequestedBy,
			}}
			if live, yes := m["live_applied"].(bool); yes {
				reply["live_applied"] = live
			}
			writeJSON(w, 200, reply)
			return
		}
	}
	writeError(w, 500, "internal", "unsupported operator response")
}

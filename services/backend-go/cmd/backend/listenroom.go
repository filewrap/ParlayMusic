package main

// Step 4 wiring: the listen-room authority + gateway bridges.
// Search resolves through the same search.query action the core
// uses (YouTube lane — room tracks are YouTube page URLs);
// group-room playback confirms through vc.* + gui.now_playing, so
// a Mini App tap and a Telegram command run the same handler.
// Re-entry requests emit a backend event the core turns into an
// owner DM with an approve callback (bot.py notify_reentry).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/listenroom"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/uds"
)

func makeListenRoom(server *uds.Server, deps *app.Deps) *listenroom.Service {
	svc := listenroom.New(deps.Store, listenroom.Hooks{
		Search:   roomSearch(server),
		Playback: roomPlayback(server),
		OnReentry: func(ownerID int64, roomID string, userID int64) {
			if !svcDMConsent(deps, ownerID) {
				return
			}
			snap, err := deps.ListenRoom.Snapshot(context.Background(), roomID, ownerID, nil)
			if err != nil {
				log.Printf("backend-go: reentry notify snapshot room %s: %v", roomID, err)
				return
			}
			token, err := deps.ListenRoom.CreateCallback(ownerID, "reentry", mustJSON(map[string]any{
				"room_id": roomID, "user_id": userID, "expected_revision": snap.Revision,
			}))
			if err != nil {
				log.Printf("backend-go: reentry callback room %s: %v", roomID, err)
				return
			}
			server.Emit("ListenRoomReentry", ownerID, map[string]any{
				"owner_id": ownerID, "room_id": roomID, "user_id": userID,
				"callback_data": "p:" + token, "room_url": deps.ListenRoom.RoomURL(roomID),
			})
		},
		OnAction: func(roomID string, userID int64, action string, track listenroom.Track, eventID string) {
			// Step 6 merge mapping (decided): queue_add is a
			// click/request signal, force_play is a play.
			// Compass: compass.event click|play (broker appends
			// to feedback_outbox; +/- rows only are forwarded to
			// Parlay-ML, so this tap is not double-counted).
			// Parlay-ML: interaction.record RoomQueueAdd|
			// RoomForcePlay via the ml broker outbox. The actual
			// playback still reaches ML once via TrackStarted/
			// Ended. Fire-and-forget: a down ML never fails the
			// room action, failures are logged.
			eventType := "click"
			if action == "force_play" {
				eventType = "play"
			}
			trackID := track.ID
			if track.YouTubeID != "" {
				trackID = "youtube:" + track.YouTubeID
			}
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if _, err := dispatchJSON(ctx, server, "compass.event", 0, userID, map[string]any{
					"user_id": userID, "track_id": trackID,
					"event_type": eventType, "event_id": eventID,
					"context": map[string]any{
						"origin": "listenroom", "room_id": roomID,
						"room_action": action,
					},
					"track": map[string]any{
						"title": track.Title, "artist": track.Artist,
						"source_url": track.SourceURL,
						"tags":       []string{}, "source": "youtube",
					},
				}); err != nil {
					log.Printf("backend-go: listenroom compass.event room=%s user=%d action=%s: %v", roomID, userID, action, err)
				}
			}()
			if deps.ML != nil {
				deps.ML.RecordRoomAction(userID, action, trackID,
					track.Title, track.Artist, track.SourceURL, eventID)
			}
		},
	})
	svc.BotUsername = deps.Config.Backend.BotUsername
	svc.MiniAppURL = deps.Config.Backend.MiniAppURL
	return svc
}

func svcDMConsent(deps *app.Deps, ownerID int64) bool {
	return deps.ListenRoom != nil && deps.ListenRoom.DMConsent(ownerID)
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

func dispatchJSON(ctx context.Context, server *uds.Server, action string, chatID, userID int64, payload any) (json.RawMessage, error) {
	raw, _ := json.Marshal(payload)
	data, err := server.Dispatch(ctx, uds.Request{
		Action: action, ChatID: chatID, HasChatID: chatID != 0,
		UserID: userID, HasUserID: userID != 0, Payload: raw,
	})
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(data)
	return out, err
}

// roomSearch adapts search.query (youtube lane) to room tracks.
func roomSearch(server *uds.Server) func(ctx context.Context, query string) ([]listenroom.Track, error) {
	return func(ctx context.Context, query string) ([]listenroom.Track, error) {
		raw, err := dispatchJSON(ctx, server, "search.query", 0, 0, map[string]any{
			"query": query, "source": "youtube", "limit": 10,
		})
		if err != nil {
			return nil, err
		}
		var resp struct {
			Results []model.Track `json:"results"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, err
		}
		out := []listenroom.Track{}
		for _, t := range resp.Results {
			out = append(out, modelToRoomTrack(t))
		}
		return out, nil
	}
}

func modelToRoomTrack(t model.Track) listenroom.Track {
	url := t.URL
	ytID := listenroom.YouTubeIDFromURL(url)
	if ytID == "" && strings.HasPrefix(t.ID, "youtube:") {
		ytID = strings.TrimPrefix(t.ID, "youtube:")
	}
	if url == "" && ytID != "" {
		url = "https://www.youtube.com/watch?v=" + ytID
	}
	rt := listenroom.Track{
		ID: t.ID, Title: t.Title, SourceURL: url, YouTubeID: ytID,
		Artist: t.Artist, Thumbnail: t.Thumbnail,
	}
	if t.DurationSec > 0 {
		d := float64(t.DurationSec)
		rt.Duration = &d
	}
	return rt
}

// roomPlayback confirms a group-room action against the real VC
// runtime and returns its playback snapshot.
func roomPlayback(server *uds.Server) func(ctx context.Context, chatID int64, action string, track *listenroom.Track, userID int64) (*listenroom.Playback, error) {
	return func(ctx context.Context, chatID int64, action string, track *listenroom.Track, userID int64) (*listenroom.Playback, error) {
		switch action {
		case "queue_add", "force_play":
			if track == nil {
				return nil, fmt.Errorf("no track resolved")
			}
			raw, err := dispatchJSON(ctx, server, "vc.play", chatID, userID, map[string]any{
				"chat_id": chatID, "query": track.SourceURL, "requested_by": userID,
			})
			if err != nil {
				return nil, err
			}
			if action == "force_play" {
				var resp struct {
					Queued     bool             `json:"queued"`
					NowPlaying model.NowPlaying `json:"now_playing"`
				}
				_ = json.Unmarshal(raw, &resp)
				if resp.Queued {
					// Preempt: move the queued track next, then skip.
					for _, item := range resp.NowPlaying.Queue {
						if item.Track.URL == track.SourceURL || item.Track.Title == track.Title {
							if _, err := dispatchJSON(ctx, server, "vc.play_next", chatID, userID, map[string]any{
								"chat_id": chatID, "track_id": item.Track.ID,
							}); err != nil {
								return nil, err
							}
							break
						}
					}
					if _, err := dispatchJSON(ctx, server, "vc.skip", chatID, userID, map[string]any{"chat_id": chatID}); err != nil {
						return nil, err
					}
				}
			}
		case "pause":
			if _, err := dispatchJSON(ctx, server, "vc.pause", chatID, userID, map[string]any{"chat_id": chatID}); err != nil {
				return nil, err
			}
		case "resume":
			if _, err := dispatchJSON(ctx, server, "vc.resume", chatID, userID, map[string]any{"chat_id": chatID}); err != nil {
				return nil, err
			}
		case "skip":
			if _, err := dispatchJSON(ctx, server, "vc.skip", chatID, userID, map[string]any{"chat_id": chatID}); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported group playback action %q", action)
		}
		return currentPlayback(ctx, server, chatID)
	}
}

func currentPlayback(ctx context.Context, server *uds.Server, chatID int64) (*listenroom.Playback, error) {
	raw, err := dispatchJSON(ctx, server, "gui.now_playing", chatID, 0, map[string]any{"chat_id": chatID})
	if err != nil {
		// Nothing playing is a confirmed idle snapshot, not a failure
		// (e.g. skip drained the queue).
		return &listenroom.Playback{Status: "idle", Queue: []listenroom.Track{}}, nil
	}
	var resp struct {
		NowPlaying model.NowPlaying `json:"now_playing"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	np := resp.NowPlaying
	pb := &listenroom.Playback{
		Status: "idle", PositionSeconds: float64(np.PositionSec), Queue: []listenroom.Track{},
	}
	if np.Track != nil {
		t := modelToRoomTrack(*np.Track)
		pb.Track = &t
		if np.Paused {
			pb.Status = "paused"
		} else {
			pb.Status = "playing"
		}
	}
	for _, item := range np.Queue {
		pb.Queue = append(pb.Queue, modelToRoomTrack(item.Track))
	}
	return pb, nil
}

// compassGateway is the step-4 gateway's Compass seam wired to the
// real step-5 broker: every method dispatches the same compass.*
// UDS action the core uses (registered by compass.Register in
// registerAll), so the Mini App and Telegram share one broker, one
// feedback_outbox, and one ml-python connection. /api/ml/picks is
// wired separately below (mlGateway -> ml.recommend, step 6).
type compassGateway struct {
	server *uds.Server
}

// compassErr maps a broker HandlerError onto the gateway's error
// shape so an ML outage answers 502 engine_unavailable, not a bare
// 500.
func compassErr(err error) error {
	var he *uds.HandlerError
	if errors.As(err, &he) {
		status := http.StatusInternalServerError
		switch he.Code {
		case uds.ErrBadRequest:
			status = http.StatusBadRequest
		case uds.ErrUnauthorized:
			status = http.StatusUnauthorized
		case uds.ErrNotFound:
			status = http.StatusNotFound
		case uds.ErrEngineUnavailable, uds.ErrDownloadFailed:
			status = http.StatusBadGateway
		case uds.ErrRateLimited:
			status = http.StatusTooManyRequests
		}
		return &listenroom.Error{Code: string(he.Code), Message: he.Message, Status: status}
	}
	return err
}

func (g compassGateway) dispatch(ctx context.Context, action string, userID int64, payload any) (json.RawMessage, error) {
	raw, err := dispatchJSON(ctx, g.server, action, 0, userID, payload)
	if err != nil {
		return nil, compassErr(err)
	}
	return raw, nil
}

// Recommend is GET /api/compass: compass.suggestions items
// ({id,title,source_url,score,reason,...} — the Mini App Track
// shape plus Compass fields, which the client ignores).
func (g compassGateway) Recommend(ctx context.Context, userID int64) (any, error) {
	raw, err := g.dispatch(ctx, "compass.suggestions", userID, map[string]any{
		"user_id": userID, "limit": 10,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	if len(resp.Items) == 0 {
		return []any{}, nil
	}
	return resp.Items, nil
}

func (g compassGateway) SetPreferences(ctx context.Context, userID int64, enabled bool, count int, quietStart, quietEnd *int, timezone string) error {
	payload := map[string]any{
		"user_id": userID, "op": "set", "enabled": enabled,
		"count": count, "timezone": timezone,
	}
	if quietStart != nil {
		payload["quiet_start"] = *quietStart
	}
	if quietEnd != nil {
		payload["quiet_end"] = *quietEnd
	}
	_, err := g.dispatch(ctx, "compass.prefs", userID, payload)
	return err
}

func (g compassGateway) Feedback(ctx context.Context, userID int64, trackID string, positive bool, eventID string) (bool, error) {
	raw, err := g.dispatch(ctx, "compass.feedback", userID, map[string]any{
		"user_id": userID, "track_id": trackID,
		"positive": positive, "event_id": eventID,
	})
	if err != nil {
		return false, err
	}
	var resp struct {
		Accepted bool `json:"accepted"`
	}
	_ = json.Unmarshal(raw, &resp)
	return resp.Accepted, nil
}

func (g compassGateway) Reset(ctx context.Context, userID int64) error {
	_, err := g.dispatch(ctx, "compass.reset", userID, map[string]any{"user_id": userID})
	return err
}

func (g compassGateway) Delete(ctx context.Context, userID int64) error {
	_, err := g.dispatch(ctx, "compass.delete", userID, map[string]any{"user_id": userID})
	return err
}

// mlGateway is the /api/ml/picks seam (step 6 merge): dispatches
// the same ml.recommend IPC action core uses, through the backend
// ml broker (token enrichment + seed-drop included), and maps items
// onto the Mini App Track shape ({id,title,source_url,...}).
type mlGateway struct {
	server *uds.Server
}

func (g mlGateway) Picks(ctx context.Context, userID int64) (any, error) {
	raw, err := dispatchJSON(ctx, g.server, "ml.recommend", 0, userID,
		map[string]any{"user_id": userID, "top_k": 10})
	if err != nil {
		return nil, compassErr(err)
	}
	var resp struct {
		Items []struct {
			Token string `json:"token"`
			Why   string `json:"why_text"`
			Track struct {
				ID        string `json:"id"`
				Title     string `json:"title"`
				Artist    string `json:"artist"`
				URL       string `json:"url"`
				Thumbnail string `json:"thumbnail"`
			} `json:"track"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, item := range resp.Items {
		out = append(out, map[string]any{
			"id": item.Track.ID, "title": item.Track.Title,
			"artist": item.Track.Artist, "source_url": item.Track.URL,
			"thumbnail": item.Track.Thumbnail,
			"token":     item.Token, "why_text": item.Why,
		})
	}
	return out, nil
}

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
	"fmt"
	"log"
	"strings"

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
			// Compass/ML feedback seam (steps 5/6): the event is
			// emitted on the same backend->core channel; until the
			// compass package lands it is logged, never faked.
			log.Printf("backend-go: listenroom action room=%s user=%d action=%s track=%s event=%s", roomID, userID, action, track.ID, eventID)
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

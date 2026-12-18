package search

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

// inlineMode mirrors vc-ts resolvers.js inlineMode (same order),
// plus music-bot's "audio <name>" mode (port group B item 13):
// "np"/"s"/"l"/"help" match only as the whole query;
// "lib"/"del"/"audio"/"search" take an argument after a space; a
// bare "lib"/"del"/"audio"/"search" (no keyword) is that mode
// with no argument; queries shorter than 3 chars (or empty) are
// hint queries. The core renders the hint/help/no-results
// articles itself from the query it already has.
func inlineMode(query string) (mode, arg string) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "hint", ""
	}
	lower := strings.ToLower(q)
	switch lower {
	case "np":
		return "np", ""
	case "s":
		return "s", ""
	case "l":
		return "l", ""
	case "help":
		return "help", ""
	}
	if m := inlineArgRe.FindStringSubmatch(q); m != nil {
		return strings.ToLower(m[1]), strings.TrimSpace(m[2])
	}
	if lower == "lib" || lower == "del" || lower == "audio" || lower == "search" {
		return lower, ""
	}
	if len([]rune(q)) < 3 {
		return "hint", q
	}
	return "search", q
}

var inlineArgRe = regexp.MustCompile(`^(?i)(lib|del|audio|search)\s+(.+)$`)

type inlineRequest struct {
	Query  string `json:"query"`
	ChatID int64  `json:"chat_id"`
}

// libraryResult is the lib/audio/del-mode result shape: a Track
// plus the local cache location the core needs to send (or
// delete) the file. cached_file_id rides on the embedded Track
// when the file-id cache knows one (item 12: the core reports
// file_ids back via cache.song.put); without one the core
// pre-uploads to the cache chat / requester DM, or offers
// cache-on-tap. SizeBytes comes from the embedded Track.
type libraryResult struct {
	model.Track
	FilePath string `json:"file_path"`
	Cached   bool   `json:"cached"`
}

// handleInline implements search.inline (§7.10, §7.12): modes
// np/s/l/lib/del/help/search/hint. The response stays
// {results, mode} — the core knows the query it sent, so it renders
// the mode-specific result kind itself (cached audio for np, share
// message for s, lyrics article for l — lyrics text via vc.lyrics
// with the same chat_id) and the static hint/help/no-results
// articles itself.
//
//   - np/s/l return [current track] (or [] when nothing is playing
//     or no chat_id — never an error).
//   - lib/audio/del return matching library entries with cached
//     file_ids when known (item 13, music-bot inline.py: lib =
//     share/article, audio = send the audio here, del = delete
//     with confirmation; the core renders each mode, library.delete
//     does the deleting).
//   - hint/help/search-without-arg return [].
//   - search mode = YouTube first + Lemonic appended, sliced to 10
//     (JioSaavn skipped — no inline use). Lemonic is always
//     attempted and skipped only if the API itself fails. Inline
//     search never errors: a failed source is skipped, and both
//     failing returns [] (the user's typing shows nothing either
//     way).
func (s *Service) handleInline(ctx context.Context, req uds.Request) (any, error) {
	var body inlineRequest
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad search.inline request: %v", err))
		}
	}
	mode, arg := inlineMode(body.Query)
	switch mode {
	case "np", "s", "l":
		track := s.currentTrack(body.ChatID)
		if track == nil {
			return map[string]any{"results": []model.Track{}, "mode": mode}, nil
		}
		return map[string]any{"results": s.enrichWithLibrary([]model.Track{*track}), "mode": mode}, nil
	case "lib", "audio", "del":
		if arg == "" {
			return map[string]any{"results": []libraryResult{}, "mode": mode}, nil
		}
		entries := s.index.Search(arg)
		results := make([]libraryResult, 0, len(entries))
		for _, e := range entries {
			track := model.Track{
				ID: e.ID, Title: e.Title, Artist: e.Artist, Source: e.Source,
				SizeBytes: e.SizeBytes,
			}
			if s.deps != nil && s.deps.Store != nil {
				if c, ok := library.NewSongCache(s.deps.Store).Get(e.ID); ok {
					track.CachedFileID = c.FileID
					track.Album = c.Album
					if c.DurationSec > 0 {
						track.DurationSec = c.DurationSec
					}
				}
			}
			results = append(results, libraryResult{
				Track:    track,
				FilePath: e.FilePath,
				Cached:   true,
			})
		}
		if len(results) > 20 {
			results = results[:20]
		}
		return map[string]any{"results": results, "mode": mode}, nil
	case "hint", "help":
		return map[string]any{"results": []model.Track{}, "mode": mode}, nil
	case "search":
		if arg == "" {
			return map[string]any{"results": []model.Track{}, "mode": mode}, nil
		}
		// Parallel fan-out + dedupe/rank (TODO1-B): inline
		// typing must not wait YouTube then Lemonic serially,
		// and the same recording must not appear twice.
		type inlineRes struct{ tracks []model.Track }
		ch := make(chan inlineRes, 2)
		go func() {
			var tracks []model.Track
			if s.deps != nil && s.deps.Registry != nil {
				if yt, err := s.deps.Registry.Search(ctx, resolver.SourceYouTube, arg, 5); err == nil {
					tracks = yt
				}
			}
			ch <- inlineRes{tracks}
		}()
		go func() {
			var tracks []model.Track
			if lem, _, err := s.lemonic.Search(ctx, s.depsRegistry(), arg, 5); err == nil {
				tracks = lem
			}
			ch <- inlineRes{tracks}
		}()
		var results []model.Track
		for i := 0; i < 2; i++ {
			results = append(results, (<-ch).tracks...)
		}
		results = dedupeRankTracks(arg, results)
		if len(results) > 10 {
			results = results[:10]
		}
		if results == nil {
			results = []model.Track{}
		}
		return map[string]any{"results": s.enrichWithLibrary(results), "mode": mode}, nil
	}
	return map[string]any{"results": []model.Track{}, "mode": mode}, nil
}

// currentTrack returns the room's current track for a chat, or nil
// when nothing is playing (no chat_id, no room, no active track).
func (s *Service) currentTrack(chatID int64) *model.Track {
	if chatID == 0 || s.deps == nil || s.deps.Store == nil {
		return nil
	}
	room, found, err := s.deps.Store.GetRoom(chatID)
	// The active track is the front of the stored list, and only
	// when the room is Playing — a queued-only room has no
	// current track.
	if err != nil || !found || !room.Playing {
		return nil
	}
	queue, err := s.deps.Store.GetQueue(chatID)
	if err != nil || len(queue) == 0 {
		return nil
	}
	track := queue[0].Track
	return &track
}

// depsRegistry returns the resolver registry (nil when unwired).
func (s *Service) depsRegistry() *resolver.Registry {
	if s.deps == nil {
		return nil
	}
	return s.deps.Registry
}

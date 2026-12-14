package search

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

// querySources is the search.query fan-out order (§7.9): youtube,
// jiosaavn, lemonic, spotify, deezer, netease. Soulseek and
// Navidrome are not in the list.
var querySources = []string{"youtube", "jiosaavn", "lemonic", "spotify", "deezer", "netease"}

// querySourceToResolver maps a fan-out source name to the registry
// source. Lemonic has no registry resolver — it is handled by the
// Lemonic client.
func querySourceToResolver(name string) (resolver.Source, bool) {
	switch name {
	case "youtube":
		return resolver.SourceYouTube, true
	case "jiosaavn":
		return resolver.SourceJioSaavn, true
	case "spotify":
		return resolver.SourceSpotify, true
	case "deezer":
		return resolver.SourceDeezer, true
	case "netease":
		return resolver.SourceNetEase, true
	}
	return "", false
}

type queryRequest struct {
	Query  string `json:"query"`
	Source string `json:"source"`
	Limit  int    `json:"limit"`
	// Typed modes (port group C items 19/22/24), riding search.query
	// so no new IPC action is minted:
	//   type=album|playlist|artist + query -> {collections}
	//   type=collection + kind + id        -> {collection, results}
	//   type=discovery                     -> {discovery rails}
	//   type=genres                        -> {genres}
	//   type=genre + genre_id              -> {results}
	// Empty/track = the original track fan-out, unchanged.
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	GenreID string `json:"genre_id"`
}

// handleTypedQuery serves the typed/discovery/genre modes above
// from the public Deezer API (resolver/collections.go).
func (s *Service) handleTypedQuery(ctx context.Context, body queryRequest) (any, error) {
	limit := body.Limit
	switch body.Type {
	case "album", "playlist", "artist":
		if strings.TrimSpace(body.Query) == "" {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, "query is required for typed search")
		}
		cols, err := resolver.TypedSearch(ctx, body.Type, body.Query, limit)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		if cols == nil {
			cols = []resolver.Collection{}
		}
		return map[string]any{"collections": cols, "results": []model.Track{},
			"type": body.Type}, nil
	case "collection":
		meta, err := resolver.CollectionMeta(ctx, body.Kind, body.ID)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		tracks, err := resolver.CollectionTracks(ctx, body.Kind, body.ID, limit)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		if tracks == nil {
			tracks = []model.Track{}
		}
		return map[string]any{"collection": meta,
			"results": s.enrichWithLibrary(tracks), "type": "collection"}, nil
	case "discovery":
		d, err := resolver.DiscoveryRails(ctx, limit)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		return map[string]any{"discovery": d, "type": "discovery"}, nil
	case "genres":
		genres, err := resolver.Genres(ctx)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		if genres == nil {
			genres = []resolver.Genre{}
		}
		return map[string]any{"genres": genres, "type": "genres"}, nil
	case "genre":
		tracks, err := resolver.GenreTracks(ctx, body.GenreID, limit)
		if err != nil {
			return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
		}
		if tracks == nil {
			tracks = []model.Track{}
		}
		return map[string]any{"results": s.enrichWithLibrary(tracks),
			"type": "genre", "genre_id": body.GenreID}, nil
	default:
		return nil, uds.NewHandlerError(uds.ErrBadRequest,
			fmt.Sprintf("unknown search type %q (want track|album|playlist|artist|collection|discovery|genres|genre)", body.Type))
	}
}

// handleQuery implements search.query (§7.9): fan-out across sources,
// per-source status, results concatenated per source and sliced to
// limit*3. Response {results, source_status} (superset per D1).
// A missing credential on one source (e.g. Spotify without
// SPOTIFY_CLIENT_ID) marks that source "failed" — it never fakes
// YouTube-attributed Spotify results and never fails the whole
// query. All sources failing -> 502 engine_unavailable naming each
// source's error. limit clamps to 1..20, default 5.
func (s *Service) handleQuery(ctx context.Context, req uds.Request) (any, error) {
	var body queryRequest
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad search.query request: %v", err))
		}
	}
	if body.Type != "" && body.Type != "track" {
		return s.handleTypedQuery(ctx, body)
	}
	query := body.Query
	if query == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "query is required")
	}
	limit := body.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	var sources []string
	switch body.Source {
	case "", "all":
		sources = querySources
	default:
		ok := false
		for _, src := range querySources {
			if src == body.Source {
				ok = true
				break
			}
		}
		if !ok {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("unknown source %q (want one of youtube|jiosaavn|lemonic|spotify|deezer|netease|all)", body.Source))
		}
		sources = []string{body.Source}
	}
	if s.deps == nil || s.deps.Registry == nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, "resolver registry is not configured")
	}
	// Bound the fan-out so the handler answers before the UDS frame
	// deadline. Per-source cap + early return below keep a slow
	// source from holding the merged answer hostage (S2).
	fanCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	type sourceResult struct {
		source string
		tracks []model.Track
		err    error
	}
	results := make(chan sourceResult, len(sources))
	for _, src := range sources {
		go func(src string) {
			srcCtx, srcCancel := context.WithTimeout(fanCtx, 8*time.Second)
			defer srcCancel()
			if src == "lemonic" {
				tracks, _, err := s.lemonic.Search(srcCtx, s.deps.Registry, query, limit)
				results <- sourceResult{source: src, tracks: tracks, err: err}
				return
			}
			resSrc, _ := querySourceToResolver(src)
			tracks, err := s.deps.Registry.Search(srcCtx, resSrc, query, limit)
			results <- sourceResult{source: src, tracks: tracks, err: err}
		}(src)
	}

	bySource := make(map[string][]model.Track, len(sources))
	status := make(map[string]string, len(sources))
	var failures []string
	// Early return: once at least half the sources answered ok
	// and a 2.5s grace since the first ok elapsed, answer with
	// what we have; stragglers are marked "timeout" honestly.
	pending := len(sources)
	okCount := 0
	var grace <-chan time.Time
	collect := func(r sourceResult) {
		pending--
		switch {
		case r.err != nil:
			status[r.source] = "failed"
			failures = append(failures, fmt.Sprintf("%s: %v", r.source, r.err))
		case len(r.tracks) == 0:
			status[r.source] = "empty"
		default:
			status[r.source] = "ok"
			bySource[r.source] = r.tracks
			okCount++
			if grace == nil {
				grace = time.After(2500 * time.Millisecond)
			}
		}
	}
	for pending > 0 {
		if okCount > 0 && okCount*2 >= len(sources) && grace == nil {
			break
		}
		select {
		case r := <-results:
			collect(r)
		case <-grace:
			grace = nil
			if okCount*2 >= len(sources) {
				pending = 0
			}
		case <-fanCtx.Done():
			pending = 0
		}
	}
	for _, src := range sources {
		if _, done := status[src]; !done {
			status[src] = "timeout"
		}
	}
	if len(failures) == len(sources) {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, fmt.Sprintf("search failed on all sources: %s", strings.Join(failures, "; ")))
	}
	var merged []model.Track
	for _, src := range sources {
		merged = append(merged, bySource[src]...)
	}
	merged = dedupeRankTracks(query, merged)
	if len(merged) > limit*3 {
		merged = merged[:limit*3]
	}
	if merged == nil {
		merged = []model.Track{}
	}
	merged = s.enrichWithLibrary(merged)
	return map[string]any{"results": merged, "source_status": status}, nil
}

// dedupeRankTracks merges cross-source results: same recording
// (normalized title+artist, duration within 3s when both known)
// appears once — the copy with a stream URL / better score
// wins — then ranks by ScoreTrack, stable for ties (S2).
func dedupeRankTracks(query string, in []model.Track) []model.Track {
	type entry struct {
		t     model.Track
		score float64
		idx   int
	}
	seen := map[string]*entry{}
	var order []*entry
	for i, t := range in {
		key := strings.Join(strings.Fields(strings.ToLower(t.Title)), " ") +
			"|" + strings.Join(strings.Fields(strings.ToLower(t.Artist)), " ")
		score := resolver.ScoreTrack(query, t)
		if t.StreamURL != "" {
			score += 0.05
		}
		if e, ok := seen[key]; ok {
			sameDur := e.t.DurationSec == 0 || t.DurationSec == 0 ||
				abs64(e.t.DurationSec-t.DurationSec) <= 3
			if sameDur {
				if score > e.score {
					e.t, e.score = t, score
				}
				continue
			}
			key += "|" + t.ID
		}
		e := &entry{t, score, i}
		seen[key] = e
		order = append(order, e)
	}
	// Stable insertion sort by score desc (lists are small).
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && order[j].score > order[j-1].score; j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
	out := make([]model.Track, len(order))
	for i, e := range order {
		out[i] = e.t
	}
	return out
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

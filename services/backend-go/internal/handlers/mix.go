// YouTube RD-mix picker — the autoplay pick (inventory §3.2).
//
// The candidate fetcher works a fallback tier chain (queue-port
// Tier 5, item 30; deep audit A 9.1-9.2): a lang/mood search
// tier when the chat set those preferences, Tier 1 the YouTube
// RD mix, Tier 2 "<clean title> similar songs", artist-channel
// candidates ("<artist> songs" — Track carries no channel id,
// so the artist search is the channel-candidate source), the
// non-YouTube ladder, and a trending/latest-hits last resort.
// Candidates pass the bad-song/duration/same-song filters,
// keep relevance order under a soft shuffle (groups of 3), and
// are resolved to playable tracks through the single resolve
// path. The autoplay buffer (autoplay.go) keeps 6 ready.
//
// Why this lives here and not in the resolver: no Related/mix
// method exists in internal/resolver, the yt-dlp daemon runs with
// noplaylist (so its Extract cannot return a mix), and this
// package may not edit the resolver. The call below is the same
// InnerTube `next` call resolver.fetchPlaylist makes for RD mixes
// (WEB client, playlistId RD<id>), with the same public InnerTube
// client key (refs/YukkiMusic-Go — a public client key, not a user
// credential; see internal/resolver/youtube_key.go) and the same
// headers the resolver's callInnerTube sends. It is not a second
// resolver: candidates are resolved to playable tracks through
// Registry.Resolve, the single resolve path.
//
// Outcomes: a zero Track with a nil error means "no pick" (the
// last track is not a YouTube track, the mix is empty, or every
// candidate is excluded or unresolvable). A non-nil error means
// the mix fetch itself failed.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/room"
)

// innerTubeMix* mirrors the resolver's InnerTube constants
// (internal/resolver/youtube.go): same base, same public key, same
// WEB client, same mobile UA.
const (
	innerTubeMixBase    = "https://m.youtube.com"
	innerTubeMixKey     = "AIzaSyAO_FJ2SlqU8Q4STEHLGCilw_Y9_11qcW8"
	innerTubeMixClient  = "WEB"
	innerTubeMixVersion = "2.20250101.01.00"
	innerTubeMixUA      = "Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Mobile Safari/537.36"
)

// mixPickerTimeout bounds one mix fetch (vc-go used 30 s).
const mixPickerTimeout = 30 * time.Second

// fetchAutoplayCandidates collects up to want ready candidates
// for req across the tier chain. A nil error with fewer than
// want (including zero) means the tiers ran and the filters
// left that many; a non-nil error means every tier fetch failed.
func fetchAutoplayCandidates(ctx context.Context, reg *resolver.Registry, req room.PickRequest, want int) ([]model.Track, error) {
	ctx, cancel := context.WithTimeout(ctx, autoplayFillTTL)
	defer cancel()
	if want <= 0 {
		want = autoplayBufferSize
	}
	poolCap := want + 6
	var pool []model.Track
	seen := map[string]bool{req.Last.ID: true}
	var lastErr error
	anyFetched := false

	add := func(track model.Track) bool {
		if len(pool) >= poolCap || track.ID == "" || seen[track.ID] {
			return len(pool) >= poolCap
		}
		seen[track.ID] = true
		if !autoplayCandidateOK(track, req, pool) {
			return false
		}
		pool = append(pool, track)
		return len(pool) >= poolCap
	}
	// resolveAdd resolves one candidate to a playable track and
	// adds it when it passes the filters with real metadata.
	resolveAdd := func(track model.Track) bool {
		if track.StreamURL != "" && !resolver.IsPreviewURL(track.StreamURL) {
			return add(track)
		}
		cctx, ccancel := context.WithTimeout(ctx, 8*time.Second)
		t, err := reg.ResolveTrack(cctx, track)
		ccancel()
		if err != nil || t.StreamURL == "" || resolver.IsPreviewURL(t.StreamURL) {
			return false
		}
		return add(t)
	}
	addIDs := func(ids []string) {
		softShuffle(ids)
		attempts := 0
		for _, id := range ids {
			if len(pool) >= poolCap || attempts >= poolCap*2 {
				return
			}
			if id == "" || seen[id] || req.Exclude[id] {
				continue
			}
			attempts++
			track, err := reg.Resolve(ctx, "yt:"+id)
			if err != nil || track.ID == "" || track.StreamURL == "" {
				continue
			}
			add(track)
		}
	}
	addSearch := func(query string) {
		if query == "" || len(pool) >= poolCap {
			return
		}
		results, err := searchLadder(ctx, reg, query, 8)
		if err != nil {
			lastErr = err
			return
		}
		anyFetched = true
		for _, t := range results {
			if resolveAdd(t) {
				return
			}
		}
	}

	// Lang/mood tier: the chat's stored preferences finally
	// drive a search, not just a filter.
	if q := langMoodQuery(req.Lang, req.Mood); q != "" {
		addSearch(q)
	}
	videoID := mixVideoID(req.Last)
	if videoID != "" {
		if ids, err := fetchMix(ctx, videoID); err != nil {
			lastErr = err
		} else {
			anyFetched = true
			addIDs(ids)
		}
		if ids, err := fetchSimilarSearch(ctx, reg, req.Last); err != nil {
			lastErr = err
		} else {
			anyFetched = true
			addIDs(ids)
		}
	}
	// Artist-channel candidates + ladder similar.
	if req.Last.Artist != "" && req.Last.Artist != "Unknown" {
		addSearch(req.Last.Artist + " songs")
	}
	if t := cleanTitleForSimilar(req.Last.Title); t != "" {
		addSearch(t + " similar songs")
	}
	// Trending last resort: only when every other tier left the
	// pool empty, so the chain never dies on an obscure seed.
	if len(pool) == 0 {
		q := "trending songs latest hits"
		if req.Lang != "" {
			q = req.Lang + " " + q
		} else if req.Mood != "" {
			q = req.Mood + " songs"
		}
		addSearch(q)
	}
	if len(pool) == 0 {
		if !anyFetched && lastErr != nil {
			return nil, lastErr
		}
		return nil, nil
	}
	pool = preferLangMood(pool, req.Lang, req.Mood)
	softShuffle(pool)
	if len(pool) > want {
		pool = pool[:want]
	}
	return pool, nil
}

// langMoodQuery builds the lang/mood search query, or "" when
// the chat set neither preference.
func langMoodQuery(lang, mood string) string {
	parts := []string{}
	if lang != "" {
		parts = append(parts, lang)
	}
	if mood != "" {
		parts = append(parts, mood)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + " songs"
}

// searchLadder searches JioSaavn/Deezer/NetEase (NetEase last:
// its picks repeatedly had no playable URL without login,
// 2026-12-12) and returns candidates in source-preference order,
// soft-shuffled within each source's relevance groups.
func searchLadder(ctx context.Context, reg *resolver.Registry, query string, limit int) ([]model.Track, error) {
	var preferred, netease []model.Track
	var lastErr error
	anyOK := false
	for _, src := range []resolver.Source{resolver.SourceJioSaavn, resolver.SourceDeezer, resolver.SourceNetEase} {
		results, err := reg.Search(ctx, src, query, limit)
		if err != nil {
			lastErr = err
			continue
		}
		anyOK = true
		softShuffle(results)
		if src == resolver.SourceNetEase {
			netease = append(netease, results...)
		} else {
			preferred = append(preferred, results...)
		}
	}
	if !anyOK {
		return nil, lastErr
	}
	return append(preferred, netease...), nil
}

// fetchSimilarSearch is autoplay Tier 2: a YouTube search for
// "<clean title> similar songs", returning the candidate video
// ids in search order. A track with no usable title yields no
// candidates (not an error) — the tier simply does not apply.
func fetchSimilarSearch(ctx context.Context, reg *resolver.Registry, last model.Track) ([]string, error) {
	title := cleanTitleForSimilar(last.Title)
	if title == "" {
		return nil, nil
	}
	results, err := reg.Search(ctx, resolver.SourceYouTube, title+" similar songs", 8)
	if err != nil {
		return nil, fmt.Errorf("mix: similar search failed: %w", err)
	}
	var ids []string
	for _, t := range results {
		if id := mixVideoID(t); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// similarTitleNoise are the bracketed tags stripped from a seed
// title before the Tier 2 search: they describe the video's
// packaging ("(Official Video)", "[HD]"), not the song, and they
// narrow the search to the same upload instead of similar songs.
var similarTitleNoise = []string{
	"official video", "official audio", "official lyric video",
	"official music video", "lyric video", "lyrics", "music video",
	"visualizer", "visualiser", "remaster", "remastered", "hd", "4k",
	"8d audio", "slowed", "reverb",
}

// cleanTitleForSimilar strips the packaging off a seed title for
// the Tier 2 search: bracketed segments that are pure noise go,
// a trailing " - Topic" (YouTube auto-generated artist channels)
// goes, and whitespace collapses. The core title is kept intact —
// "(feat. X)" and "(From ...)" segments that name the song stay,
// because they are part of what "similar" means. An empty result
// falls back to the original title.
func cleanTitleForSimilar(title string) string {
	t := strings.TrimSpace(title)
	// Strip bracketed noise segments, repeatedly (a title can
	// carry "(Official Video) [HD]").
	for {
		start := strings.IndexAny(t, "([")
		if start < 0 {
			break
		}
		closer := byte(')')
		if t[start] == '[' {
			closer = ']'
		}
		end := strings.IndexByte(t[start+1:], closer)
		if end < 0 {
			break
		}
		end += start + 1
		inner := strings.ToLower(strings.TrimSpace(t[start+1 : end]))
		noise := false
		for _, n := range similarTitleNoise {
			if strings.Contains(inner, n) {
				noise = true
				break
			}
		}
		if !noise {
			break
		}
		t = strings.TrimSpace(t[:start] + " " + t[end+1:])
	}
	t = strings.TrimSuffix(t, " - Topic")
	t = strings.TrimSuffix(t, "- Topic")
	t = strings.Join(strings.Fields(t), " ")
	if t == "" {
		return strings.Join(strings.Fields(title), " ")
	}
	return t
}

// mixVideoID extracts the 11-char YouTube video id from a track's
// id (bare, or with a yt:/youtube: query prefix — the core's
// literal tracks may carry the prefix even though the resolver
// itself emits bare ids) or URL, or "" when the track is not a
// YouTube video.
func mixVideoID(track model.Track) string {
	if id := extractBareYouTubeID(track.ID); id != "" {
		return id
	}
	return resolver.ExtractYouTubeID(track.URL)
}

// extractBareYouTubeID strips a yt:/youtube: prefix (if any) and
// then extracts the video id the way the resolver does.
func extractBareYouTubeID(s string) string {
	q := strings.TrimSpace(s)
	lower := strings.ToLower(q)
	for _, p := range []string{"yt:", "youtube:"} {
		if strings.HasPrefix(lower, p) {
			q = q[len(p):]
			break
		}
	}
	return resolver.ExtractYouTubeID(q)
}

// fetchMix runs one InnerTube `next` call for the RD mix of
// videoID and returns the candidate video ids in mix order.
func fetchMix(ctx context.Context, videoID string) ([]string, error) {
	body, err := json.Marshal(map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName": innerTubeMixClient, "clientVersion": innerTubeMixVersion,
		}},
		"playlistId": "RD" + videoID,
	})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/youtubei/v1/next?key=%s", innerTubeMixBase, innerTubeMixKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", innerTubeMixUA)
	client := &http.Client{Timeout: mixPickerTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mix: innertube next request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mix: innertube next error: HTTP %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("mix: innertube next: read failed: %w", err)
	}
	return parseMixJSON(bodyBytes, videoID)
}

// parseMixJSON extracts the candidate video ids, in mix order,
// from one InnerTube `next` response body.
func parseMixJSON(bodyBytes []byte, videoID string) ([]string, error) {
	var result map[string]any
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, fmt.Errorf("mix: innertube next: bad JSON: %w", err)
	}
	items, ok := digMix(result, "contents", "twoColumnWatchNextResults", "playlist", "playlist", "contents").([]any)
	if !ok {
		return nil, fmt.Errorf("mix: mix contents not found for RD%s", videoID)
	}
	var out []string
	for _, item := range items {
		vid, ok := digMix(item, "playlistPanelVideoRenderer").(map[string]any)
		if !ok {
			continue
		}
		id, _ := vid["videoId"].(string)
		if id == "" {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

// digMix walks a decoded JSON tree by keys (the resolver's dig,
// re-implemented here because it is unexported there).
func digMix(node any, keys ...string) any {
	cur := node
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

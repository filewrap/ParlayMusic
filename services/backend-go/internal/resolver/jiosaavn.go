// JioSaavn resolver — jsvn-tgvc proxy (BENCHMARKS.md §2–§3, locked).
//
// Strategy: ONE /song call (0.32 s measured) for a single id, or
// search + parallel /song enrichment (0.51 s) for free text. Clear
// URLs, NO DES-ECB — Phase 1 proved no crypto exists in this path
// (the proxy returns clear aac.saavncdn.com URLs).
//
// Quality selection (the locked correction, BENCHMARKS.md §3.6):
// select 320_KBPS, fallback 160_KBPS, then media_url. The old code
// took 96_KBPS — that must NOT be copied.
//
// Duration is a "m:ss" clock string — parsed with ParseDuration
// (the old Number("4:28") bug returned NaN -> 0; do not repeat it).
//
// Stream URLs are short-lived signed URLs (~2 min expiry, proven
// Phase 1: a URL fetched ~2 min earlier 404s). They must be used
// promptly after resolve or re-resolved; do NOT cache them long
// (Phase 4 cache must honour this).
//
// Port sources: refs/TGVCBot apps/tgvcbot/src/providers/jiosaavn.ts
// (search /song shapes), services/vc-ts/src/resolvers.js
// (searchJioSaavn / resolveJioSaavnSong / enrichJioSaavnDurations).
package resolver

import (
	"context"
	"crypto/des"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// JioSaavn proxy bases, tried in order. saavn.dev is unreachable
// from the sandbox (HTTP 000) but may answer on the user's host.
var jioSaavnBases = []string{
	"https://jsvn-tgvc.vercel.app",
	"https://saavn.dev/api",
}

// JioSaavnResolver resolves JioSaavn ids (jsvn:<id>) and free text.
type JioSaavnResolver struct{}

// NewJioSaavnResolver builds a JioSaavn resolver.
func NewJioSaavnResolver() *JioSaavnResolver { return &JioSaavnResolver{} }

// Source implements Resolver.
func (j *JioSaavnResolver) Source() Source { return SourceJioSaavn }

// jioSaavnRaw is the union of the /search result and /song payload
// shapes (TGVCBot JioSaavnSongResponse / JioSaavnSearchResponse).
type jioSaavnRaw struct {
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	Song           string            `json:"song"`
	Singers        string            `json:"singers"`
	PrimaryArtists string            `json:"primary_artists"`
	Duration       any               `json:"duration"`
	PermaURL       string            `json:"perma_url"`
	URL            string            `json:"url"`
	Image          string            `json:"image"`
	MediaURL       string            `json:"media_url"`
	MediaURLs      map[string]string `json:"media_urls"`
	MoreInfo       *struct {
		Singers  string `json:"singers"`
		Duration any    `json:"duration"`
	} `json:"more_info"`
}

// selectJioSaavnStreamURL picks the stream URL: 320_KBPS first,
// then 160_KBPS, then media_url. 96_KBPS is never selected while a
// higher quality exists — the old code's 96 kbps selection was the
// quality bug BENCHMARKS.md §3.6 orders fixed.
func selectJioSaavnStreamURL(r jioSaavnRaw) string {
	if r.MediaURLs != nil {
		if u := r.MediaURLs["320_KBPS"]; u != "" {
			return u
		}
		if u := r.MediaURLs["160_KBPS"]; u != "" {
			return u
		}
	}
	return r.MediaURL
}

func jioSaavnTrack(r jioSaavnRaw) Track {
	singers := r.Singers
	if singers == "" && r.MoreInfo != nil {
		singers = r.MoreInfo.Singers
	}
	if singers == "" {
		singers = r.PrimaryArtists
	}
	if singers == "" {
		singers = "Unknown"
	}
	title := r.Title
	if title == "" {
		title = r.Song
	}
	if title == "" {
		title = "Unknown"
	}
	duration := r.Duration
	if duration == nil && r.MoreInfo != nil {
		duration = r.MoreInfo.Duration
	}
	durSec := ParseDuration(duration)
	t := Track{
		ID:          "jsvn:" + r.ID,
		Title:       cleanTitle(title),
		Artist:      singers,
		Source:      string(SourceJioSaavn),
		DurationSec: int64(durSec),
		DurationStr: FormatDurationStr(durSec, false),
		URL:         r.PermaURL,
		Thumbnail:   r.Image,
	}
	if t.URL == "" {
		t.URL = r.URL
	}
	if u := selectJioSaavnStreamURL(r); u != "" {
		t.StreamURL = u
	}
	return t
}

// --- Official JioSaavn API (primary; proxy URLs 404 from VPS) ---
// The jsvn-tgvc proxy returns unsigned aac.saavncdn.com URLs that
// 404 from this host (verified 2026-12-11, every quality, any
// headers). The official api.php search + song.getDetails +
// DES-ECB decrypt of encrypted_media_url (key "38346591", the
// well-known web-player key) yields a signed CDN URL that streams
// at full speed from the VPS (320k: 512KiB in 75ms measured).
const jioSaavnOfficialBase = "https://www.jiosaavn.com/api.php?_format=json&_marker=0&api_version=4&ctx=web6dot0"

var jioSaavnHeaders = map[string]string{
	"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
	"Referer":    "https://www.jiosaavn.com/",
}

type jioOfficialSong struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	Image    string `json:"image"`
	PermaURL string `json:"perma_url"`
	MoreInfo struct {
		Duration          any    `json:"duration"`
		EncryptedMediaURL string `json:"encrypted_media_url"`
		Has320            string `json:"320kbps"`
	} `json:"more_info"`
}

func decryptJioSaavnURL(enc string) string {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(raw) == 0 || len(raw)%8 != 0 {
		return ""
	}
	c, err := des.NewCipher([]byte("38346591"))
	if err != nil {
		return ""
	}
	pt := make([]byte, len(raw))
	for i := 0; i < len(raw); i += 8 {
		c.Decrypt(pt[i:i+8], raw[i:i+8])
	}
	u := strings.TrimRight(string(pt), "\x00\x01\x02\x03\x04\x05\x06\x07\x08")
	// Decrypted URL is the 96k variant; upgrade quality in path.
	if strings.Contains(u, "_96.mp4") {
		u = strings.Replace(u, "_96.mp4", "_320.mp4", 1)
	}
	return u
}

func (s jioOfficialSong) track() Track {
	durSec := ParseDuration(s.MoreInfo.Duration)
	artist := s.Subtitle
	if i := strings.Index(artist, " - "); i > 0 {
		artist = artist[:i]
	}
	if artist == "" {
		artist = "Unknown"
	}
	img := strings.Replace(s.Image, "150x150", "500x500", 1)
	return Track{
		ID: "jsvn:" + s.ID, Title: cleanTitle(s.Title), Artist: artist,
		Source: string(SourceJioSaavn), DurationSec: int64(durSec),
		DurationStr: FormatDurationStr(durSec, false),
		URL:         s.PermaURL, Thumbnail: img,
		StreamURL: decryptJioSaavnURL(s.MoreInfo.EncryptedMediaURL),
	}
}

func (j *JioSaavnResolver) officialSearch(ctx context.Context, query string, limit int) ([]Track, error) {
	u := jioSaavnOfficialBase + "&__call=search.getResults&p=1&n=" +
		fmt.Sprint(limit) + "&q=" + url.QueryEscape(query)
	var data struct {
		Results []jioOfficialSong `json:"results"`
	}
	if err := getJSON(ctx, u, jioSaavnHeaders, &data); err != nil {
		return nil, err
	}
	if len(data.Results) == 0 {
		return nil, engineUnavailable(SourceJioSaavn, "no JioSaavn results for %q", query)
	}
	// Search payload has no encrypted_media_url: fetch details per id.
	ids := make([]string, len(data.Results))
	for i, r := range data.Results {
		ids[i] = r.ID
	}
	details, err := j.officialDetails(ctx, ids)
	if err != nil {
		return nil, err
	}
	return details, nil
}

func (j *JioSaavnResolver) officialDetails(ctx context.Context, ids []string) ([]Track, error) {
	u := jioSaavnOfficialBase + "&__call=song.getDetails&pids=" +
		url.QueryEscape(strings.Join(ids, ","))
	var data struct {
		Songs []jioOfficialSong `json:"songs"`
	}
	if err := getJSON(ctx, u, jioSaavnHeaders, &data); err != nil {
		return nil, err
	}
	var tracks []Track
	for _, s := range data.Songs {
		if t := s.track(); t.StreamURL != "" {
			tracks = append(tracks, t)
		}
	}
	if len(tracks) == 0 {
		return nil, engineUnavailable(SourceJioSaavn, "JioSaavn details carried no stream URL")
	}
	return tracks, nil
}

// Resolve handles jsvn:<id>, a bare JioSaavn id, or free text
// (top search hit).
func (j *JioSaavnResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	lower := strings.ToLower(q)
	if strings.HasPrefix(lower, "jsvn:") {
		return j.resolveSong(ctx, strings.TrimSpace(q[len("jsvn:"):]))
	}
	if strings.HasPrefix(lower, "jiosaavn:") {
		q = strings.TrimSpace(q[len("jiosaavn:"):])
	} else if !strings.ContainsAny(q, " \t") {
		// Bare single-token id — one /song call.
		if t, err := j.resolveSong(ctx, q); err == nil {
			return t, nil
		}
		// Not an id after all: fall through to search.
	}
	if tracks, err := j.officialSearch(ctx, q, 5); err == nil && len(tracks) > 0 {
		if best, ok := bestHit(q, tracks); ok {
			return best, nil
		}
	}
	tracks, err := j.Search(ctx, q, 5)
	if err != nil {
		return Track{}, err
	}
	if len(tracks) == 0 {
		return Track{}, engineUnavailable(SourceJioSaavn, "no JioSaavn results for %q", query)
	}
	best, _ := bestHit(q, tracks)
	return best, nil
}

// Search runs one /search call, then enriches each result with a
// parallel /song lookup (the search payload carries no duration and
// no media URL — vc-ts enrichJioSaavnDurations).
func (j *JioSaavnResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 5
	}
	q := strings.TrimSpace(strings.TrimPrefix(query, "jiosaavn:"))
	if q == "" {
		return nil, engineUnavailable(SourceJioSaavn, "empty search query")
	}
	if tracks, err := j.officialSearch(ctx, q, limit); err == nil {
		return tracks, nil
	}
	var errs []string
	for _, base := range jioSaavnBases {
		var searchURL string
		if strings.Contains(base, "saavn.dev") {
			searchURL = base + "/search/songs?query=" + url.QueryEscape(q)
		} else {
			searchURL = base + "/search?query=" + url.QueryEscape(q)
		}
		var data struct {
			Results []jioSaavnRaw `json:"results"`
			Data    *struct {
				Results []jioSaavnRaw `json:"results"`
			} `json:"data"`
		}
		if err := getJSON(ctx, searchURL, nil, &data); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		raw := data.Results
		if raw == nil && data.Data != nil {
			raw = data.Data.Results
		}
		if len(raw) == 0 {
			return []Track{}, nil
		}
		if len(raw) > limit {
			raw = raw[:limit]
		}
		tracks := make([]Track, len(raw))
		for i, r := range raw {
			tracks[i] = jioSaavnTrack(r)
		}
		j.enrichDurations(ctx, tracks)
		return tracks, nil
	}
	return nil, engineUnavailable(SourceJioSaavn, "JioSaavn search unavailable (tried %s): %s",
		strings.Join(jioSaavnBases, ", "), strings.Join(errs, "; "))
}

// resolveSong runs one /song?id= call (0.32 s measured).
func (j *JioSaavnResolver) resolveSong(ctx context.Context, id string) (Track, error) {
	if tracks, err := j.officialDetails(ctx, []string{id}); err == nil && len(tracks) > 0 {
		return tracks[0], nil
	}
	var errs []string
	for _, base := range jioSaavnBases {
		var songURL string
		if strings.Contains(base, "saavn.dev") {
			songURL = base + "/songs/" + url.PathEscape(id)
		} else {
			songURL = base + "/song?id=" + url.QueryEscape(id)
		}
		var data struct {
			jioSaavnRaw
			Data []jioSaavnRaw `json:"data"`
		}
		if err := getJSON(ctx, songURL, nil, &data); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		raw := data.jioSaavnRaw
		if len(data.Data) > 0 {
			raw = data.Data[0]
		}
		if raw.ID == "" && raw.Song == "" && raw.Title == "" {
			errs = append(errs, fmt.Sprintf("%s: empty song payload", base))
			continue
		}
		return jioSaavnTrack(raw), nil
	}
	return Track{}, engineUnavailable(SourceJioSaavn, "JioSaavn song lookup failed: %s", strings.Join(errs, "; "))
}

// enrichDurations fills duration + stream URL for results that lack
// them, with one parallel /song lookup each (vc-ts
// enrichJioSaavnDurations). A failed lookup leaves that track's
// duration at 0 rather than inventing a value.
func (j *JioSaavnResolver) enrichDurations(ctx context.Context, tracks []Track) {
	var wg sync.WaitGroup
	for i := range tracks {
		if tracks[i].DurationSec > 0 && tracks[i].StreamURL != "" {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := strings.TrimPrefix(tracks[i].ID, "jsvn:")
			full, err := j.resolveSong(ctx, id)
			if err != nil {
				return
			}
			if tracks[i].DurationSec <= 0 {
				tracks[i].DurationSec = full.DurationSec
				tracks[i].DurationStr = full.DurationStr
			}
			if tracks[i].StreamURL == "" {
				tracks[i].StreamURL = full.StreamURL
			}
		}(i)
	}
	wg.Wait()
}

// Download fetches the 320 kbps AAC stream URL directly (plain HTTP
// GET — the URL is a clear CDN URL, no crypto) into destDir.
func (j *JioSaavnResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	runID := NewRunID()
	if track.StreamURL == "" {
		full, err := j.Resolve(ctx, track.ID)
		if err != nil {
			return DownloadResult{}, err
		}
		track = full
	}
	if track.StreamURL == "" {
		return DownloadResult{}, engineUnavailable(SourceJioSaavn, "JioSaavn track %s has no stream URL", track.ID)
	}
	name := SanitizeFilename(track.Artist+" - "+track.Title) + ".mp4"
	return downloadHTTP(ctx, track, destDir, name, track.StreamURL, runID, onProgress)
}

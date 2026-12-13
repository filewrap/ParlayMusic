package resolver

// SoundCloud, Apple Music, Tidal and M3U8 lanes (ported 2026-12-12
// after per-source examination: these were named in the design
// inventory but had no resolver in tree; Tidal + the Apple native
// shape landed 2026-12-13, port group B item 10).
//
// SoundCloud: yt-dlp daemon extract (scsearch: for free text,
// direct URL otherwise) — the same daemon TikTok/YouTube use; the
// extracted stream URL serves bytes directly (NoxBeats links.cpp
// SoundCloud shape; on.soundcloud.com short links included).
// Apple Music: audio is DRM-locked, no playable stream exists;
// resolve metadata natively via the iTunes Lookup API (NoxBeats
// links.cpp parse_apple_link + lookup, music-bot resolver.py
// _resolve_apple), yt-dlp extract as fallback, then the caller
// ladders the title+artist through the free-text ladder (handled
// in Registry.Resolve by returning metadata with empty StreamURL
// + Title/Artist).
// Tidal: same metadata-only shape — og:title scrape ("Artist -
// Title", music-bot resolver.py _resolve_tidal; link regex from
// TgMusicBot downloader/api.go), then the ladder plays it. No
// third-party API key (TgMusicBot's api.go needed one).
// M3U8: direct HLS playlist URL; StreamURL is the playlist and
// the voice layer streams segments (voice.openHLS).

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

const (
	SourceSoundCloud Source = "soundcloud"
	SourceApple      Source = "apple"
	SourceTidal      Source = "tidal"
	SourceShazam     Source = "shazam"
	SourceM3U8       Source = "m3u8"
)

var (
	soundCloudURLRe = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.|m\.|on\.)?soundcloud\.com/([^?\s]+)`)
	appleURLRe      = regexp.MustCompile(`(?i)(?:https?://)?music\.apple\.com/([^?\s]+)`)
	// TgMusicBot downloader/api.go Tidal pattern, widened to the
	// numeric-id browse form music-bot resolver.py matches.
	tidalURLRe  = regexp.MustCompile(`(?i)https?://(?:www\.|listen\.)?tidal\.com/(?:browse/)?(track|album|playlist)/([a-zA-Z0-9-]+)`)
	shazamURLRe = regexp.MustCompile(`(?i)https?://(?:www\.)?shazam\.com/(?:[a-z]{2}(?:-[a-z]{2})?/)?(song|track)/(\d+)`)
)

// SoundCloudResolver resolves SoundCloud URLs/search via yt-dlp.
type SoundCloudResolver struct{ ytdlp *YtDlpClient }

func NewSoundCloudResolver(ytdlp *YtDlpClient) *SoundCloudResolver {
	return &SoundCloudResolver{ytdlp: ytdlp}
}
func (s *SoundCloudResolver) Source() Source { return SourceSoundCloud }

func (s *SoundCloudResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	target := q
	if soundCloudURLRe.FindString(q) == "" {
		target = "scsearch1:" + strings.TrimPrefix(strings.ToLower(q), "soundcloud:")
	}
	info, err := s.ytdlp.Extract(ctx, target)
	if err != nil {
		return Track{}, engineUnavailable(SourceSoundCloud, "yt-dlp extract: %v", err)
	}
	t := trackFromYtInfo(info, string(SourceSoundCloud), q)
	if t.StreamURL == "" {
		return Track{}, engineUnavailable(SourceSoundCloud, "no stream URL for %q", query)
	}
	return t, nil
}

func (s *SoundCloudResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 5
	}
	info, err := s.ytdlp.Extract(ctx, fmt.Sprintf("scsearch%d:%s", limit, query))
	if err != nil {
		return nil, engineUnavailable(SourceSoundCloud, "yt-dlp search: %v", err)
	}
	var out []Track
	if entries, ok := info["entries"].([]any); ok {
		for _, e := range entries {
			if m, ok := e.(map[string]any); ok {
				out = append(out, trackFromYtInfo(m, string(SourceSoundCloud), query))
			}
		}
	}
	if len(out) == 0 && info["title"] != nil {
		out = append(out, trackFromYtInfo(info, string(SourceSoundCloud), query))
	}
	return out, nil
}

func (s *SoundCloudResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	if destDir == "" {
		destDir = DefaultDownloadDir()
	}
	path, err := s.ytdlp.Download(ctx, track.URL, destDir)
	if err != nil {
		return DownloadResult{}, err
	}
	return DownloadResult{FilePath: path, Track: track, RunID: NewRunID()}, nil
}

// AppleResolver: metadata only (DRM audio); ladder plays it.
// Native shape first (iTunes Lookup, NoxBeats links.cpp), yt-dlp
// extract only when the lookup yields nothing (playlist links,
// regional catalogue gaps).
type AppleResolver struct {
	ytdlp *YtDlpClient
	links *linkResolver
}

func NewAppleResolver(ytdlp *YtDlpClient) *AppleResolver {
	return &AppleResolver{ytdlp: ytdlp, links: newLinkResolver()}
}
func (a *AppleResolver) Source() Source { return SourceApple }

func (a *AppleResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	if t, ok := a.resolveITunes(ctx, q); ok {
		return t, nil
	}
	info, err := a.ytdlp.Extract(ctx, q)
	if err != nil {
		return Track{}, engineUnavailable(SourceApple, "iTunes lookup empty and yt-dlp extract failed: %v", err)
	}
	t := trackFromYtInfo(info, string(SourceApple), query)
	t.StreamURL = "" // DRM: never a playable URL
	if t.Title == "" {
		return Track{}, engineUnavailable(SourceApple, "no metadata for %q", query)
	}
	return t, nil
}

// resolveITunes is the NoxBeats Apple path: parse the link, look
// the id up, take the track (song link / album ?i=) or the first
// album track. Metadata only — StreamURL stays empty for the
// ladder.
func (a *AppleResolver) resolveITunes(ctx context.Context, q string) (Track, bool) {
	albumID, trackID := appleIDs(q)
	if albumID == "" && trackID == "" {
		return Track{}, false
	}
	target, entity := trackID, ""
	if target == "" {
		target, entity = albumID, "song"
	}
	results, err := a.links.itunesLookupByID(ctx, target, entity)
	if err != nil || len(results) == 0 {
		return Track{}, false
	}
	for _, r := range results {
		if r.WrapperType != "track" && r.Kind != "song" {
			continue
		}
		if r.TrackName == "" {
			continue
		}
		t := Track{
			ID:        "apple:" + target,
			Title:     r.TrackName,
			Artist:    r.ArtistName,
			Album:     r.CollectionName,
			Source:    string(SourceApple),
			URL:       q,
			Thumbnail: r.ArtworkURL100,
		}
		if r.TrackTimeMillis > 0 {
			t.DurationSec = r.TrackTimeMillis / 1000
		}
		return t, true
	}
	return Track{}, false
}

// TidalResolver: metadata only (DRM audio); ladder plays it.
// og:title scrape per music-bot resolver.py _resolve_tidal.
type TidalResolver struct{ links *linkResolver }

func NewTidalResolver() *TidalResolver {
	return &TidalResolver{links: newLinkResolver()}
}
func (t *TidalResolver) Source() Source { return SourceTidal }

func (t *TidalResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	m := tidalURLRe.FindStringSubmatch(q)
	if m == nil {
		return Track{}, engineUnavailable(SourceTidal, "not a Tidal track/album link: %q", query)
	}
	page := q
	if t.links.tidalBase != "" {
		page = t.links.tidalBase + "/" + m[1] + "/" + m[2]
	}
	artist, title, ok := t.links.tidalArtistTitle(ctx, page)
	if !ok {
		return Track{}, engineUnavailable(SourceTidal, "could not read Tidal page metadata for %q (og:title scrape failed)", query)
	}
	return Track{
		ID:     "tidal:" + m[2],
		Title:  title,
		Artist: artist,
		Source: string(SourceTidal),
		URL:    q,
	}, nil
}

func (t *TidalResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceTidal, "Tidal has no public search API here; resolve a direct link")
}

func (t *TidalResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, engineUnavailable(SourceTidal, "Tidal audio is DRM-locked; no download")
}

// ShazamResolver: a Shazam link maps to its Apple Music song
// (music-bot resolver.py _shazam_to_apple), then the Apple lane's
// metadata + ladder play it.
type ShazamResolver struct {
	apple *AppleResolver
	links *linkResolver
}

func NewShazamResolver(apple *AppleResolver) *ShazamResolver {
	return &ShazamResolver{apple: apple, links: newLinkResolver()}
}
func (s *ShazamResolver) Source() Source { return SourceShazam }

func (s *ShazamResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	appleURL := s.links.shazamToApple(ctx, q)
	if appleURL == q {
		return Track{}, engineUnavailable(SourceShazam, "could not map Shazam link %q to an Apple Music song", query)
	}
	t, err := s.apple.Resolve(ctx, appleURL)
	if err != nil {
		return Track{}, err
	}
	t.Source = string(SourceShazam)
	t.URL = q
	return t, nil
}

func (s *ShazamResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceShazam, "Shazam has no search here; resolve a direct link")
}

func (s *ShazamResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, engineUnavailable(SourceShazam, "Shazam is a recognition link, not a download source")
}

func (a *AppleResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceApple, "Apple Music has no public search API here; resolve a direct link")
}

func (a *AppleResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, engineUnavailable(SourceApple, "Apple Music audio is DRM-locked; no download")
}

// M3U8Resolver: direct HLS playlist.
type M3U8Resolver struct{}

func NewM3U8Resolver() *M3U8Resolver   { return &M3U8Resolver{} }
func (m *M3U8Resolver) Source() Source { return SourceM3U8 }

func (m *M3U8Resolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	if !strings.Contains(strings.ToLower(q), ".m3u8") {
		return Track{}, engineUnavailable(SourceM3U8, "not an .m3u8 URL: %q", query)
	}
	return Track{ID: "m3u8:" + q, Title: "HLS stream", Source: string(SourceM3U8),
		URL: q, StreamURL: q, IsLive: true}, nil
}

func (m *M3U8Resolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceM3U8, "M3U8 has no search; resolve a direct playlist URL")
}

func (m *M3U8Resolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, engineUnavailable(SourceM3U8, "HLS stream has no file download")
}

func trackFromYtInfo(info map[string]any, source, query string) Track {
	get := func(k string) string {
		if v, ok := info[k].(string); ok {
			return v
		}
		return ""
	}
	t := Track{
		ID:        get("id"),
		Title:     get("title"),
		Artist:    get("uploader"),
		Source:    source,
		URL:       get("webpage_url"),
		StreamURL: get("url"),
		Thumbnail: get("thumbnail"),
	}
	if t.Artist == "" {
		t.Artist = get("artist")
	}
	if t.URL == "" {
		t.URL = query
	}
	if d, ok := info["duration"].(float64); ok {
		t.DurationSec = int64(d)
	}
	if t.StreamURL == "" {
		if fmts, ok := info["formats"].([]any); ok {
			for i := len(fmts) - 1; i >= 0; i-- {
				if f, ok := fmts[i].(map[string]any); ok {
					if u, ok := f["url"].(string); ok && u != "" {
						t.StreamURL = u
						break
					}
				}
			}
		}
	}
	return t
}

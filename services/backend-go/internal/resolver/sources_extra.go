package resolver

// SoundCloud, Apple Music and M3U8 lanes (ported 2026-12-12 after
// per-source examination: these were named in the design inventory
// but had no resolver in tree).
//
// SoundCloud: yt-dlp daemon extract (scsearch: for free text,
// direct URL otherwise) — the same daemon TikTok/YouTube use; the
// extracted stream URL serves bytes directly.
// Apple Music: audio is DRM-locked, no playable stream exists;
// resolve metadata via yt-dlp extract, then the caller ladders the
// title+artist through JioSaavn/Deezer (handled in Registry.Resolve
// by returning metadata with empty StreamURL + Title/Artist, and
// the ladder fallback below in appleLadderQuery).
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
	SourceM3U8       Source = "m3u8"
)

var (
	soundCloudURLRe = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.|m\.)?soundcloud\.com/([^?\s]+)`)
	appleURLRe      = regexp.MustCompile(`(?i)(?:https?://)?music\.apple\.com/([^?\s]+)`)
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
type AppleResolver struct{ ytdlp *YtDlpClient }

func NewAppleResolver(ytdlp *YtDlpClient) *AppleResolver {
	return &AppleResolver{ytdlp: ytdlp}
}
func (a *AppleResolver) Source() Source { return SourceApple }

func (a *AppleResolver) Resolve(ctx context.Context, query string) (Track, error) {
	info, err := a.ytdlp.Extract(ctx, strings.TrimSpace(query))
	if err != nil {
		return Track{}, engineUnavailable(SourceApple, "yt-dlp extract: %v", err)
	}
	t := trackFromYtInfo(info, string(SourceApple), query)
	t.StreamURL = "" // DRM: never a playable URL
	if t.Title == "" {
		return Track{}, engineUnavailable(SourceApple, "no metadata for %q", query)
	}
	return t, nil
}

func (a *AppleResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceApple, "Apple Music has no public search API here; resolve a direct link")
}

func (a *AppleResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, engineUnavailable(SourceApple, "Apple Music audio is DRM-locked; no download")
}

// M3U8Resolver: direct HLS playlist.
type M3U8Resolver struct{}

func NewM3U8Resolver() *M3U8Resolver  { return &M3U8Resolver{} }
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

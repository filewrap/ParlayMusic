// YouTube provides metadata and links to the official player. It is not a
// server-side source of audio, Telegram voice/video, or downloadable media.
package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"parlay/backend-go/internal/pot"
)

var videoID = regexp.MustCompile("^[A-Za-z0-9_-]{11}$")
var playlistID = regexp.MustCompile("^[A-Za-z0-9_-]{1,150}$")

func youtubeURL(raw string) *url.URL {
	q := strings.TrimSpace(raw)
	if strings.HasPrefix(q, "//") {
		q = "https:" + q
	} else if !strings.Contains(q, "://") {
		q = "https://" + q
	}
	u, err := url.Parse(q)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	return u
}
func hostMatches(h, d string) bool {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h == d || strings.HasSuffix(h, "."+d)
}
func platformHost(h string) bool {
	return hostMatches(h, "youtube.com") || hostMatches(h, "youtu.be") || hostMatches(h, "youtube-nocookie.com")
}
func IsYouTubeURL(raw string) bool {
	u := youtubeURL(raw)
	return u != nil && platformHost(u.Hostname())
}
func isYouTubeMediaURL(raw string) bool {
	u := youtubeURL(raw)
	return u != nil && (platformHost(u.Hostname()) || hostMatches(u.Hostname(), "googlevideo.com") || hostMatches(u.Hostname(), "youtube.googleapis.com"))
}

func ExtractYouTubeID(raw string) string {
	q := strings.TrimSpace(raw)
	if videoID.MatchString(q) {
		return q
	}
	u := youtubeURL(q)
	if u == nil || !platformHost(u.Hostname()) {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	parts := strings.Split(path, "/")
	v := ""
	switch {
	case hostMatches(u.Hostname(), "youtu.be") && len(parts) == 1:
		v = parts[0]
	case path == "watch":
		v = u.Query().Get("v")
	case len(parts) == 2 && (parts[0] == "embed" || parts[0] == "shorts" || parts[0] == "live"):
		v = parts[1]
	}
	if videoID.MatchString(v) {
		return v
	}
	return ""
}
func ExtractYouTubePlaylistID(raw string) string {
	u := youtubeURL(raw)
	if u == nil || !platformHost(u.Hostname()) {
		return ""
	}
	v := u.Query().Get("list")
	if playlistID.MatchString(v) {
		return v
	}
	return ""
}
func IsYouTubeMedia(t Track) bool {
	src := strings.ToLower(t.Source)
	return src == "youtube" || src == "public" || src == "piped" || src == "invidious" || src == "yt" || src == "yuki" || strings.HasPrefix(strings.ToLower(t.ID), "yt:") || strings.HasPrefix(strings.ToLower(t.ID), "youtube:") || isYouTubeMediaURL(t.URL) || isYouTubeMediaURL(t.StreamURL)
}
func explicitYouTubeInput(q string) bool {
	k := strings.ToLower(strings.TrimSpace(q))
	return ExtractYouTubeID(q) != "" || isYouTubeMediaURL(q) || strings.HasPrefix(k, "youtube:") || strings.HasPrefix(k, "yt:") || strings.HasPrefix(k, "ytsearch") || strings.HasPrefix(k, "public:") || strings.HasPrefix(k, "piped:") || strings.HasPrefix(k, "invidious:")
}

var ErrYouTubePlayerOnly = errors.New("YouTube playback is available in the visible Mini App player or on YouTube, not via Telegram voice or download. For voice, choose an authorized upload or library source")

func YouTubePlaybackError(query string) error {
	q := strings.TrimSpace(query)
	if strings.HasPrefix(strings.ToLower(q), "youtube:") {
		q = q[len("youtube:"):]
	}
	if id := ExtractYouTubeID(q); id != "" {
		return fmt.Errorf("%w: https://www.youtube.com/watch?v=%s", ErrYouTubePlayerOnly, id)
	}
	return ErrYouTubePlayerOnly
}

type MetadataError struct{ Code string }

func (e *MetadataError) Error() string {
	switch e.Code {
	case "not_configured":
		return "YouTube search is not configured. Paste a YouTube video link instead."
	case "quota":
		return "YouTube search quota has been reached. Paste a video link or try later."
	case "denied":
		return "YouTube did not authorize this metadata request. Paste a video link or open YouTube."
	case "rate_limited":
		return "YouTube metadata requests are rate-limited. Try later."
	case "transient":
		return "YouTube search is temporarily unavailable."
	default:
		return "YouTube metadata is unavailable."
	}
}

type YouTubeResolver struct {
	client *http.Client
	key    string
	wait   func(context.Context) error
}

func NewYouTubeResolver(_ *YtDlpClient) *YouTubeResolver {
	return &YouTubeResolver{key: strings.TrimSpace(os.Getenv("PARLAY_YOUTUBE_DATA_API_KEY")), client: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, wait: func(ctx context.Context) error {
		t := time.NewTimer(250 * time.Millisecond)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}}
}
func (*YouTubeResolver) Source() Source { return SourceYouTube }
func (*YouTubeResolver) POStatus(context.Context) pot.Status {
	return pot.Status{Acceptance: "not used: official player only", NewestTokenAge: -1, OldestTokenAge: -1, LastMintAge: -1, LastForbiddenAge: -1}
}
func (*YouTubeResolver) Resolve(_ context.Context, q string) (Track, error) {
	return Track{}, YouTubePlaybackError(q)
}
func (*YouTubeResolver) Download(_ context.Context, t Track, _ string, _ ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, YouTubePlaybackError(t.URL)
}
func watchTrack(id, title, artist string) Track {
	if title == "" {
		title = "YouTube video"
	}
	return Track{ID: id, Source: string(SourceYouTube), URL: "https://www.youtube.com/watch?v=" + id, Title: title, Artist: artist}
}
func (y *YouTubeResolver) Search(ctx context.Context, q string, limit int) ([]Track, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, errors.New("empty search query")
	}
	if id := ExtractYouTubeID(q); id != "" {
		return []Track{watchTrack(id, "", "")}, nil
	}
	if explicitYouTubeInput(q) {
		return nil, errors.New("use a link to one YouTube video")
	}
	if y.key == "" {
		return nil, &MetadataError{"not_configured"}
	}
	if limit <= 0 {
		limit = 5
	}
	if limit > 50 {
		limit = 50
	}
	params := url.Values{"part": {"snippet"}, "type": {"video"}, "q": {q}, "maxResults": {fmt.Sprint(limit)}, "videoEmbeddable": {"true"}}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/youtube/v3/search?"+params.Encode(), nil)
		if err != nil {
			return nil, &MetadataError{"unavailable"}
		}
		req.Header.Set("X-Goog-Api-Key", y.key)
		resp, err := y.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &MetadataError{"transient"}
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if readErr != nil {
			return nil, &MetadataError{"transient"}
		}
		if resp.StatusCode == 500 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
			// An explicit upstream Retry-After is not a prompt to retry earlier.
			if attempt == 0 && resp.Header.Get("Retry-After") == "" {
				if err := y.wait(ctx); err != nil {
					return nil, err
				}
				continue
			}
			return nil, &MetadataError{"transient"}
		}
		if resp.StatusCode != 200 {
			code := "unavailable"
			switch resp.StatusCode {
			case 401, 403:
				code = "denied"
			case 429:
				code = "rate_limited"
			}
			var envelope struct {
				Error struct{ Errors []struct{ Reason string } }
			}
			if resp.StatusCode == 403 && json.Unmarshal(body, &envelope) == nil {
				for _, e := range envelope.Error.Errors {
					switch e.Reason {
					case "quotaExceeded", "dailyLimitExceeded":
						code = "quota"
					case "rateLimitExceeded", "userRateLimitExceeded":
						code = "rate_limited"
					}
				}
			}
			return nil, &MetadataError{code}
		}
		var res struct {
			Items []struct {
				ID      struct{ VideoID string }
				Snippet struct{ Title, ChannelTitle string }
			}
		}
		if err := json.Unmarshal(body, &res); err != nil || res.Items == nil {
			return nil, &MetadataError{"unavailable"}
		}
		tracks := make([]Track, 0, len(res.Items))
		for _, v := range res.Items {
			if videoID.MatchString(v.ID.VideoID) {
				tracks = append(tracks, watchTrack(v.ID.VideoID, html.UnescapeString(v.Snippet.Title), html.UnescapeString(v.Snippet.ChannelTitle)))
			}
		}
		return tracks, nil
	}
}

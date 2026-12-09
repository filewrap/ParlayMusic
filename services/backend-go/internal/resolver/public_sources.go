// Invidious/Piped public front-ends (unification step 7): graft of
// Parlay media/public_sources.py into the resolver chain.
//
// Cookieless: plain HTTP JSON APIs, no cookies, no sign-in, no
// PO-token. Invidious is asked to proxy the stream through its own
// IP (local=true) so the playback URL points at the instance, not
// googlevideo.com; Piped already returns proxied URLs.
//
// Config-gated: unlike the Python original there are NO built-in
// default instances (public instances increasingly disable their
// API, and silently depending on a third party's instance is an
// operator decision). The source exists only when the operator sets
// PARLAY_INVIDIOUS and/or PARLAY_PIPED (comma-separated base URLs,
// tried in order, rotation on failure — ideally self-hosted).
// Unset = the YouTube chain is exactly as before.
//
// Placement in the chain: a new registered source ("public",
// public:/invidious:/piped: query prefixes) AND the last fallback
// inside YouTube Resolve/Search after native InnerTube and the
// PO-token yt-dlp daemon have both failed. Tracks keep
// Source="youtube" with the bare video id, so queue/cache/download
// handling is unchanged; only the stream URL comes from the
// instance.
package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// SourcePublic is the Invidious/Piped resolver lane.
const SourcePublic Source = "public"

const publicUserAgent = "Mozilla/5.0 (X11; Linux x86_64) parlay/0.2"

// PublicResolver resolves/searches via configured Invidious/Piped
// instances. The zero value (no instances) is disabled: every call
// answers engine_unavailable naming the env vars.
type PublicResolver struct {
	invidious []string
	piped     []string
	client    *http.Client
}

// NewPublicResolver builds the resolver from PARLAY_INVIDIOUS /
// PARLAY_PIPED. Both unset = disabled (config-gated).
func NewPublicResolver() *PublicResolver {
	return &PublicResolver{
		invidious: parseInstanceList(os.Getenv("PARLAY_INVIDIOUS")),
		piped:     parseInstanceList(os.Getenv("PARLAY_PIPED")),
		client:    &http.Client{Timeout: 8 * time.Second},
	}
}

// NewPublicResolverWithInstances is the explicit form (tests).
func NewPublicResolverWithInstances(invidious, piped []string, client *http.Client) *PublicResolver {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	return &PublicResolver{
		invidious: parseInstanceList(strings.Join(invidious, ",")),
		piped:     parseInstanceList(strings.Join(piped, ",")),
		client:    client,
	}
}

func parseInstanceList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimRight(strings.TrimSpace(part), "/")
		if part == "" {
			continue
		}
		if u, err := url.Parse(part); err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https") {
			continue // a malformed instance is skipped, never dialed
		}
		out = append(out, part)
	}
	return out
}

// Enabled reports whether any instance is configured.
func (p *PublicResolver) Enabled() bool {
	return p != nil && (len(p.invidious) > 0 || len(p.piped) > 0)
}

// Source implements Resolver.
func (p *PublicResolver) Source() Source { return SourcePublic }

func (p *PublicResolver) disabledErr() error {
	return &ErrMissingCredential{Source: SourcePublic,
		Missing: "PARLAY_INVIDIOUS / PARLAY_PIPED",
		Detail:  "no Invidious/Piped instance configured (config-gated source)"}
}

// stripPublicPrefix removes a public:/invidious:/piped: lane prefix.
func stripPublicPrefix(q string) string {
	lower := strings.ToLower(q)
	for _, prefix := range []string{"public:", "invidious:", "piped:"} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(q[len(prefix):])
		}
	}
	return q
}

// Resolve handles a YouTube URL/id or free text (top search hit)
// through the configured instances.
func (p *PublicResolver) Resolve(ctx context.Context, query string) (Track, error) {
	if !p.Enabled() {
		return Track{}, p.disabledErr()
	}
	q := stripPublicPrefix(strings.TrimSpace(query))
	if q == "" {
		return Track{}, engineUnavailable(SourcePublic, "empty query")
	}
	if vid := ExtractYouTubeID(q); vid != "" {
		return p.ResolveVideoID(ctx, vid)
	}
	tracks, err := p.Search(ctx, q, 1)
	if err != nil {
		return Track{}, err
	}
	if len(tracks) == 0 {
		return Track{}, engineUnavailable(SourcePublic, "no public-source results for %q", q)
	}
	return p.ResolveVideoID(ctx, tracks[0].ID)
}

// ResolveVideoID fetches the best audio stream for one video id,
// rotating instances on failure (Invidious first, then Piped —
// the Python original's order).
func (p *PublicResolver) ResolveVideoID(ctx context.Context, vid string) (Track, error) {
	if !p.Enabled() {
		return Track{}, p.disabledErr()
	}
	var errs []string
	for _, base := range p.invidious {
		track, err := p.invidiousStream(ctx, base, vid)
		if err == nil {
			return track, nil
		}
		errs = append(errs, fmt.Sprintf("invidious %s: %v", base, err))
	}
	for _, base := range p.piped {
		track, err := p.pipedStream(ctx, base, vid)
		if err == nil {
			return track, nil
		}
		errs = append(errs, fmt.Sprintf("piped %s: %v", base, err))
	}
	return Track{}, engineUnavailable(SourcePublic,
		"no instance resolved %s (%s)", vid, strings.Join(errs, "; "))
}

// Search returns metadata matches from the first instance that
// answers with usable results.
func (p *PublicResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	if !p.Enabled() {
		return nil, p.disabledErr()
	}
	if limit <= 0 {
		limit = 5
	}
	q := stripPublicPrefix(strings.TrimSpace(query))
	if q == "" {
		return nil, engineUnavailable(SourcePublic, "empty search query")
	}
	var errs []string
	for _, base := range p.invidious {
		tracks, err := p.invidiousSearch(ctx, base, q, limit)
		if err == nil && len(tracks) > 0 {
			return tracks, nil
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("invidious %s: %v", base, err))
		}
	}
	for _, base := range p.piped {
		tracks, err := p.pipedSearch(ctx, base, q, limit)
		if err == nil && len(tracks) > 0 {
			return tracks, nil
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("piped %s: %v", base, err))
		}
	}
	if len(errs) > 0 {
		return nil, engineUnavailable(SourcePublic,
			"public-source search failed (%s)", strings.Join(errs, "; "))
	}
	return nil, engineUnavailable(SourcePublic, "no public-source results for %q", q)
}

// Download fetches the resolved stream URL to a file (the proxied
// instance URL is a plain HTTP audio stream).
func (p *PublicResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	if track.StreamURL == "" {
		resolved, err := p.ResolveVideoID(ctx, ExtractYouTubeID(track.ID))
		if err != nil {
			return DownloadResult{}, err
		}
		track.StreamURL = resolved.StreamURL
		if track.Title == "" {
			track.Title = resolved.Title
		}
	}
	name := SanitizeFilename(track.Artist+" - "+track.Title) + ".webm"
	return downloadHTTP(ctx, track, destDir, name, track.StreamURL, NewRunID(), onProgress)
}

func (p *PublicResolver) getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", publicUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func publicTrack(vid, title, artist string, durationSec int64, streamURL string) Track {
	if title == "" {
		title = vid
	}
	t := Track{
		ID: vid, Title: title, Artist: artist,
		Source: string(SourceYouTube),
		URL:    "https://www.youtube.com/watch?v=" + vid,
	}
	if durationSec > 0 {
		t.DurationSec = durationSec
		t.DurationStr = FormatDurationStr(int(durationSec), false)
	}
	t.StreamURL = streamURL
	return t
}

// bitrateKbps normalises a bits/sec field (number or string) for
// ranking; -1 when unknown.
func bitrateKbps(v any) float64 {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		n, _ = strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		return -1
	}
	if n <= 0 {
		return -1
	}
	return n / 1000
}

func (p *PublicResolver) invidiousSearch(ctx context.Context, base, query string, limit int) ([]Track, error) {
	params := url.Values{"q": {query}, "type": {"video"}}
	var data []struct {
		VideoID       string `json:"videoId"`
		Title         string `json:"title"`
		Author        string `json:"author"`
		LengthSeconds int64  `json:"lengthSeconds"`
		LiveNow       bool   `json:"liveNow"`
	}
	if err := p.getJSON(ctx, base+"/api/v1/search?"+params.Encode(), &data); err != nil {
		return nil, err
	}
	var out []Track
	for _, e := range data {
		if len(e.VideoID) != 11 || e.LiveNow {
			continue
		}
		out = append(out, publicTrack(e.VideoID, e.Title, e.Author, e.LengthSeconds, ""))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (p *PublicResolver) invidiousStream(ctx context.Context, base, vid string) (Track, error) {
	// local=true: the instance proxies the media through its own IP.
	var data struct {
		Title         string `json:"title"`
		Author        string `json:"author"`
		LengthSeconds int64  `json:"lengthSeconds"`
		Adaptive      []struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Bitrate any    `json:"bitrate"`
		} `json:"adaptiveFormats"`
	}
	if err := p.getJSON(ctx, base+"/api/v1/videos/"+url.PathEscape(vid)+"?local=true", &data); err != nil {
		return Track{}, err
	}
	bestURL, bestAbr := "", -1.0
	for _, f := range data.Adaptive {
		if !strings.HasPrefix(f.Type, "audio/") || f.URL == "" {
			continue
		}
		if abr := bitrateKbps(f.Bitrate); abr > bestAbr {
			bestURL, bestAbr = f.URL, abr
		}
	}
	if bestURL == "" {
		return Track{}, fmt.Errorf("no audio format in response")
	}
	// Proxied URLs may be relative to the instance.
	if ref, err := url.Parse(bestURL); err == nil && !ref.IsAbs() {
		if b, err := url.Parse(base + "/"); err == nil {
			bestURL = b.ResolveReference(ref).String()
		}
	}
	return publicTrack(vid, data.Title, data.Author, data.LengthSeconds, bestURL), nil
}

func (p *PublicResolver) pipedSearch(ctx context.Context, base, query string, limit int) ([]Track, error) {
	params := url.Values{"q": {query}, "filter": {"videos"}}
	var data struct {
		Items []struct {
			URL          string `json:"url"`
			Title        string `json:"title"`
			UploaderName string `json:"uploaderName"`
			Duration     int64  `json:"duration"`
			IsShort      bool   `json:"isShort"`
		} `json:"items"`
	}
	if err := p.getJSON(ctx, base+"/search?"+params.Encode(), &data); err != nil {
		return nil, err
	}
	var out []Track
	for _, e := range data.Items {
		vid := ""
		if u, err := url.Parse(e.URL); err == nil {
			vid = u.Query().Get("v")
		}
		if len(vid) != 11 || e.IsShort {
			continue
		}
		out = append(out, publicTrack(vid, e.Title, e.UploaderName, e.Duration, ""))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (p *PublicResolver) pipedStream(ctx context.Context, base, vid string) (Track, error) {
	var data struct {
		Title        string `json:"title"`
		Uploader     string `json:"uploader"`
		Duration     int64  `json:"duration"`
		AudioStreams []struct {
			URL     string `json:"url"`
			Bitrate any    `json:"bitrate"`
		} `json:"audioStreams"`
	}
	if err := p.getJSON(ctx, base+"/streams/"+url.PathEscape(vid), &data); err != nil {
		return Track{}, err
	}
	bestURL, bestAbr := "", -1.0
	for _, s := range data.AudioStreams {
		if s.URL == "" {
			continue
		}
		if abr := bitrateKbps(s.Bitrate); abr > bestAbr {
			bestURL, bestAbr = s.URL, abr
		}
	}
	if bestURL == "" {
		return Track{}, fmt.Errorf("no audio stream in response")
	}
	return publicTrack(vid, data.Title, data.Uploader, data.Duration, bestURL), nil
}

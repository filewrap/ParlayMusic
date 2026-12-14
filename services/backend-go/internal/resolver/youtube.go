// YouTube resolver — native Go InnerTube (BENCHMARKS.md §2, locked).
//
// Resolve order (probe 2026-11-05, same video dQw4w9WgXcQ, bytes
// verified on both the VPS and the sandbox):
//  1. Native InnerTube ANDROID_VR player — 199 ms VPS / 615 ms
//     sandbox. Works on both IPs, no cookies. A web-minted PO token
//     from the bgutil sidecar (internal/pot) rides on the player
//     call as serviceIntegrityDimensions.poToken; when the sidecar
//     is down the call proceeds tokenless, exactly as before.
//     ANDROID is the player fallback (0.81 s).
//  2. Warm yt-dlp daemon using its explicit PO-token-aware android_vr
//     configuration. The daemon tries cookieless first and only uses
//     the configured cookie file for an authentication-gated retry.
//
// There is deliberately no NubCoders or ANDROID stream fallback
// here. The one third-party lane is the operator-configured
// Invidious/Piped source (public_sources.go, step 7): config-gated,
// cookieless, last in the chain. A resolver success must identify
// a source whose media URL can actually be opened; otherwise the
// request fails honestly.
//
// WEB player is UNPLAYABLE (metadata only), so the player call uses
// ANDROID_VR; search uses ANDROID first — WEB
// gets WAF 403 on datacenter IPs (VPS 2026-11-04: WEB search 403,
// resolves 6–13 s through the fallback chain) — with WEB second
// (params=CAASAhAB, video-only results) and the daemon last.
//
// Stream URL = streamingData.adaptiveFormats itag 251 (Opus) first,
// then 140 (AAC). Formats that carry only a signatureCipher (no direct
// URL) are skipped — those go to the warm yt-dlp daemon fallback,
// which is the only yt-dlp path in the backend.
//
// Port sources: refs/YukkiMusic-Go internal/platforms/youtube.go
// (callInnerTube, fetchVideo, parseNodes, extractVideoID),
// refs/ParvatiMusic bot/src/platforms/youtube.rs (call_innertube,
// search/player contexts), refs/ArcMusic internal/platforms/youtube.go.
package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"parlay/backend-go/internal/pot"
)

// InnerTube client identities. WEB is for search (its client version
// comes from the refs); ANDROID_VR / ANDROID are for player (measured
// playability OK in Phase 1; IOS 19.29.1 answered HTTP 400 — stale
// client version, not retried).
const (
	innerTubeBase         = "https://m.youtube.com"
	innerTubeWeb          = "WEB"
	innerTubeWebVer       = "2.20250101.01.00"
	innerTubeAndroidVR    = "ANDROID_VR"
	innerTubeAndroidVRVer = "1.62.27"
	innerTubeAndroid      = "ANDROID"
	innerTubeAndroidVer   = "20.10.38"
)

// innerTubeUA is the mobile UA both refs send with InnerTube calls.
const innerTubeUA = "Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Mobile Safari/537.36"

var (
	youtubeLinkRe = regexp.MustCompile(`(?i)^(?:https?://)?(?:www\.|m\.|music\.)?(?:youtube\.com|youtu\.be)/\S+`)
	videoIDRe1    = regexp.MustCompile(`(?i)(?:youtube\.com/(?:watch\?v=|embed/|shorts/|live/)|youtu\.be/)([A-Za-z0-9_-]{11})`)
	videoIDRe2    = regexp.MustCompile(`(?:v=|/)([0-9A-Za-z_-]{11})`)
	playlistIDRe1 = regexp.MustCompile(`(?i)(?:youtube\.com|music\.youtube\.com).*(?:\?|&)list=([A-Za-z0-9_-]+)`)
	playlistIDRe2 = regexp.MustCompile(`list=([0-9A-Za-z_-]+)`)
	bareVideoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// YouTubeResolver resolves YouTube URLs, bare 11-char ids and
// free-text search via native InnerTube.
type YouTubeResolver struct {
	ytdlp *YtDlpClient
	// pot mints web PO tokens from the bgutil sidecar (internal/pot).
	// The token rides on every player call as
	// serviceIntegrityDimensions.poToken and on the yt-dlp daemon
	// fallback as params.po_token ("android_vr.player+<token>"). A dead
	// sidecar degrades to the old tokenless behavior — Token just
	// returns "" — so this field is never nil-checked at use sites.
	pot *pot.Client
	// public is the config-gated Invidious/Piped lane (step 7):
	// last fallback after native InnerTube and the daemon, only
	// when the operator configured instances. Nil/disabled = the
	// chain is exactly as before.
	public *PublicResolver
}

// NewYouTubeResolver builds a YouTube resolver. ytdlp may be nil —
// the daemon fallback is then unavailable and ciphered formats fail
// honestly instead of silently.
func NewYouTubeResolver(ytdlp *YtDlpClient) *YouTubeResolver {
	return &YouTubeResolver{ytdlp: ytdlp, pot: pot.NewClient()}
}

// Source implements Resolver.
func (y *YouTubeResolver) Source() Source { return SourceYouTube }

// POStatus is the po.status health snapshot from the shared
// PO-token client (sidecar reachability, token ages, last mint,
// last 403). See internal/pot.Status.
func (y *YouTubeResolver) POStatus(ctx context.Context) pot.Status {
	return y.pot.Status(ctx)
}

// ExtractYouTubeID returns the 11-char video id in a YouTube URL or
// bare id, or "" when the input is not a YouTube video reference.
// Ported from YukkiMusic-Go extractVideoID (videoIDRe1 then Re2),
// with CanGet's host gate applied first: the loose Re2 pattern
// would otherwise match any 11-char run in a Spotify/TikTok URL.
func ExtractYouTubeID(input string) string {
	q := strings.TrimSpace(input)
	if bareVideoIDRe.MatchString(q) {
		return q
	}
	if !youtubeLinkRe.MatchString(q) {
		return ""
	}
	if m := videoIDRe1.FindStringSubmatch(q); m != nil {
		return m[1]
	}
	if m := videoIDRe2.FindStringSubmatch(q); m != nil {
		return m[1]
	}
	return ""
}

// ExtractYouTubePlaylistID returns the playlist id in a YouTube URL,
// or "".
func ExtractYouTubePlaylistID(input string) string {
	if m := playlistIDRe1.FindStringSubmatch(input); m != nil {
		return m[1]
	}
	if m := playlistIDRe2.FindStringSubmatch(input); m != nil {
		return m[1]
	}
	return ""
}

// IsYouTubeURL reports whether input looks like a YouTube link.
func IsYouTubeURL(input string) bool { return youtubeLinkRe.MatchString(strings.TrimSpace(input)) }

// Resolve handles a YouTube URL, a bare video id, a playlist URL
// (first track) or free text (top search hit).
func (y *YouTubeResolver) Resolve(ctx context.Context, query string) (Track, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return Track{}, engineUnavailable(SourceYouTube, "empty query")
	}
	if pid := ExtractYouTubePlaylistID(q); pid != "" && ExtractYouTubeID(q) == "" {
		tracks, err := y.fetchPlaylist(ctx, pid, 1)
		if err != nil {
			return Track{}, err
		}
		if len(tracks) == 0 {
			return Track{}, engineUnavailable(SourceYouTube, "playlist %s has no playable tracks", pid)
		}
		return tracks[0], nil
	}
	if vid := ExtractYouTubeID(q); vid != "" {
		// Primary: native InnerTube ANDROID_VR player (probe
		// 2026-11-05: 199 ms VPS / 615 ms sandbox, works on both
		// IPs, no cookies, no subprocess) with a web-minted PO
		// token attached when the sidecar is up.
		track, err := y.fetchVideo(ctx, vid)
		if err == nil {
			return track, nil
		}
		// Native player failed: use only the PO-token-aware yt-dlp
		// daemon. NubCoders is intentionally not part of playback.
		if y.ytdlp != nil {
			if dt, derr := y.resolveViaDaemon(ctx, vid); derr == nil {
				return dt, nil
			} else if pt, perr := y.publicFallback(ctx, vid); perr == nil {
				return pt, nil
			} else {
				return Track{}, fmt.Errorf("youtube resolve failed for %s: native ANDROID_VR (%v); PO-token yt-dlp also failed: %v", vid, err, derr)
			}
		}
		if pt, perr := y.publicFallback(ctx, vid); perr == nil {
			return pt, nil
		}
		return Track{}, err
	}
	// Free text: search for metadata, then resolve the selected video
	// through the same native-player/PO-token daemon path.
	//
	// Alternate-hit walk (port group A item 3, Parvati play.rs): a
	// per-video block (age gate, region block, removed) on the top
	// hit must not fail the play when the next search hits are the
	// same song on another upload. Walk up to alternateHitCap hits,
	// each through the full per-video fallback chain, and only fail
	// when every walked hit is blocked. An exact-id/URL query never
	// walks — the user named that video (handled above).
	tracks, err := y.Search(ctx, q, alternateHitCap)
	if err != nil {
		return Track{}, err
	}
	if len(tracks) == 0 {
		return Track{}, engineUnavailable(SourceYouTube, "no YouTube results for %q", q)
	}
	return walkAlternateHits(rankHits(q, tracks), func(hit Track) (Track, error) {
		return y.resolveSearchHit(ctx, hit)
	})
}

// alternateHitCap bounds the alternate-hit walk: the top hit plus
// three alternates (Parvati play.rs cap 4).
const alternateHitCap = 4

// walkAlternateHits tries hits in search order, at most
// alternateHitCap of them, returning the first that resolves to a
// playable stream. Duplicate ids are tried once.
func walkAlternateHits(hits []Track, try func(Track) (Track, error)) (Track, error) {
	seen := map[string]bool{}
	var lastErr error
	tried := 0
	for _, hit := range hits {
		if tried >= alternateHitCap {
			break
		}
		if hit.ID == "" || seen[hit.ID] {
			continue
		}
		seen[hit.ID] = true
		tried++
		track, err := try(hit)
		if err == nil && track.StreamURL != "" {
			if tried > 1 {
				log.Printf("youtube: alternate hit %d (%s) resolved after blocked top hit(s)", tried, hit.ID)
			}
			return track, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = engineUnavailable(SourceYouTube, "video %s resolved as metadata only; no verified audio stream", hit.ID)
		}
	}
	if lastErr != nil {
		return Track{}, lastErr
	}
	return Track{}, engineUnavailable(SourceYouTube, "no playable YouTube hit")
}

// resolveSearchHit resolves one search hit (metadata + video ID)
// to a playable stream: native player, then the PO-token yt-dlp
// daemon, then the public-source fallback — the per-video chain
// the alternate-hit walk repeats per hit.
func (y *YouTubeResolver) resolveSearchHit(ctx context.Context, hit Track) (Track, error) {
	resolved, err := y.fetchVideo(ctx, hit.ID)
	if err == nil && resolved.StreamURL != "" {
		if resolved.Title == "" {
			resolved.Title = hit.Title
		}
		return resolved, nil
	}
	if y.ytdlp != nil {
		dstart := time.Now()
		if dt, derr := y.resolveViaDaemon(ctx, hit.ID); derr == nil && dt.StreamURL != "" {
			log.Printf("youtube: resolve daemon ok in %s", time.Since(dstart))
			return dt, nil
		} else {
			log.Printf("youtube: resolve daemon failed in %s: %v", time.Since(dstart), derr)
		}
	}
	if pt, perr := y.publicFallback(ctx, hit.ID); perr == nil && pt.StreamURL != "" {
		return pt, nil
	}
	return Track{}, engineUnavailable(SourceYouTube, "video %s resolved as metadata only; no verified audio stream", hit.ID)
}

// Search runs an InnerTube search (ANDROID first — WEB gets WAF 403 on
// datacenter IPs — falling back to WEB, then daemon). Each stage logs
// its duration so a slow resolve names the slow stage.
func (y *YouTubeResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 5
	}
	if strings.TrimSpace(query) == "" {
		return nil, engineUnavailable(SourceYouTube, "empty search query")
	}

	// 1. Try ANDROID search (survives the WAF 403 that kills WEB on datacenter IPs)
	androidPayload := map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName": innerTubeAndroid, "clientVersion": innerTubeAndroidVer,
		}},
		"query": query,
	}
	var result map[string]any
	start := time.Now()
	if err := y.callInnerTube(ctx, "search", innerTubeAndroid, innerTubeAndroidVer, androidPayload, &result); err == nil {
		var tracks []Track
		parseVideoNodes(result, &tracks, limit)
		if len(tracks) > 0 {
			log.Printf("youtube: search ANDROID ok in %s (%d tracks)", time.Since(start), len(tracks))
			return tracks, nil
		}
		log.Printf("youtube: search ANDROID ok in %s but 0 tracks", time.Since(start))
	} else {
		log.Printf("youtube: search ANDROID failed in %s: %v", time.Since(start), err)
	}

	// 2. Fallback to WEB search
	webPayload := map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName": innerTubeWeb, "clientVersion": innerTubeWebVer,
		}},
		"query":  query,
		"params": "CAASAhAB",
	}
	result = nil
	start = time.Now()
	if err := y.callInnerTube(ctx, "search", innerTubeWeb, innerTubeWebVer, webPayload, &result); err == nil {
		var tracks []Track
		parseVideoNodes(result, &tracks, limit)
		if len(tracks) > 0 {
			log.Printf("youtube: search WEB ok in %s (%d tracks)", time.Since(start), len(tracks))
			return tracks, nil
		}
		log.Printf("youtube: search WEB ok in %s but 0 tracks", time.Since(start))
	} else {
		log.Printf("youtube: search WEB failed in %s: %v", time.Since(start), err)
	}

	// 3. Fallback to yt-dlp daemon search
	if y.ytdlp != nil {
		start = time.Now()
		if dt, derr := y.searchViaDaemon(ctx, query); derr == nil && dt.ID != "" {
			log.Printf("youtube: search daemon ok in %s", time.Since(start))
			return []Track{dt}, nil
		} else {
			log.Printf("youtube: search daemon failed in %s: %v", time.Since(start), derr)
		}
	}

	// 4. Config-gated Invidious/Piped search (step 7), only when
	// the operator configured instances.
	if y.public.Enabled() {
		if tracks, err := y.public.Search(ctx, query, limit); err == nil && len(tracks) > 0 {
			log.Printf("youtube: search public-source ok (%d tracks)", len(tracks))
			return tracks, nil
		} else if err != nil {
			log.Printf("youtube: search public-source failed: %v", err)
		}
	}

	return nil, engineUnavailable(SourceYouTube, "no YouTube results for %q", query)
}

// publicFallback is the step-7 Invidious/Piped last resort for one
// video id; disabled (no instances configured) answers an error
// the caller ignores in favour of its own honest failure.
func (y *YouTubeResolver) publicFallback(ctx context.Context, vid string) (Track, error) {
	if !y.public.Enabled() {
		return Track{}, engineUnavailable(SourcePublic, "not configured")
	}
	track, err := y.public.ResolveVideoID(ctx, vid)
	if err == nil {
		log.Printf("youtube: resolve public-source ok for %s", vid)
	}
	return track, err
}

// fetchVideo resolves one video id via the ANDROID_VR player call,
// returning title, duration and the best
// adaptive audio stream URL (itag 251 Opus, else 140 AAC). A
// web-minted PO token (internal/pot, bound to the video id) rides
// on every player call as serviceIntegrityDimensions.poToken. A
// 403 / LOGIN_REQUIRED — the signature of a stale or rejected
// token — refreshes the token once (bypass_cache) and retries that
// same client once; anything else fails over to the next client.
func (y *YouTubeResolver) fetchVideo(ctx context.Context, videoID string) (Track, error) {
	var lastErr error
	for _, client := range []struct{ name, ver string }{
		{innerTubeAndroidVR, innerTubeAndroidVRVer},
	} {
		track, err := y.fetchVideoWithClient(ctx, videoID, client.name, client.ver, false)
		if err == nil {
			return track, nil
		}
		lastErr = err
		if isPoTokenFailure(err) {
			y.pot.RecordForbidden(videoID, "android_vr", poFailureKind(err))
			log.Printf("youtube: player %s PO-token failure, refreshing token and retrying once", client.name)
			track, err2 := y.fetchVideoWithClient(ctx, videoID, client.name, client.ver, true)
			if err2 == nil {
				return track, nil
			}
			if isPoTokenFailure(err2) {
				y.pot.RecordForbidden(videoID, "android_vr", poFailureKind(err2))
			}
			lastErr = err2
		}
	}
	if lastErr == nil {
		lastErr = engineUnavailable(SourceYouTube, "video %s: no playable response", videoID)
	}
	return Track{}, lastErr
}

// poFailureKind classifies a PO-token failure for po.status
// ("http_403" | "login_required"); call only when
// isPoTokenFailure is true.
func poFailureKind(err error) string {
	if err != nil && strings.Contains(err.Error(), "LOGIN_REQUIRED") {
		return "login_required"
	}
	return "http_403"
}

// isPoTokenFailure reports whether an InnerTube player failure
// looks like a rejected/stale PO token: an HTTP 403 from the
// player endpoint, or a LOGIN_REQUIRED playability status (the
// VPS symptom: ANDROID answers LOGIN_REQUIRED on every video).
func isPoTokenFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 403") || strings.Contains(msg, "LOGIN_REQUIRED")
}

// fetchVideoWithClient runs one player call for one client. When
// refresh is true the PO token is force-refreshed (bypass_cache)
// first. A failed token fetch just means no token is attached —
// the call proceeds tokenless, exactly as before the sidecar
// existed. The token VALUE is never logged, only whether one was
// attached and which client it rode on.
func (y *YouTubeResolver) fetchVideoWithClient(ctx context.Context, videoID, clientName, clientVersion string, refresh bool) (Track, error) {
	var token string
	var err error
	if refresh {
		token, err = y.pot.Refresh(ctx, videoID)
	} else {
		token, err = y.pot.Token(ctx, videoID)
	}
	if err != nil {
		token = ""
	}
	payload := map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName": clientName, "clientVersion": clientVersion,
		}},
		"videoId": videoID,
	}
	if token != "" {
		payload["serviceIntegrityDimensions"] = map[string]any{"poToken": token}
	}
	var result map[string]any
	start := time.Now()
	if err := y.callInnerTube(ctx, "player", clientName, clientVersion, payload, &result); err != nil {
		log.Printf("youtube: player %s failed in %s: %v", clientName, time.Since(start), err)
		return Track{}, err
	}
	if status, _ := dig(result, "playabilityStatus", "status").(string); status != "" && status != "OK" {
		reason, _ := dig(result, "playabilityStatus", "reason").(string)
		err := engineUnavailable(SourceYouTube, "video %s not playable (status %s: %s)", videoID, status, reason)
		log.Printf("youtube: player %s not playable in %s: %v", clientName, time.Since(start), err)
		return Track{}, err
	}
	track, err := trackFromPlayer(result, videoID)
	if err != nil {
		log.Printf("youtube: player %s parse failed in %s: %v", clientName, time.Since(start), err)
		return Track{}, err
	}
	log.Printf("youtube: player %s ok in %s (po_token attached=%v)", clientName, time.Since(start), token != "")
	return track, nil
}

// fetchPlaylist resolves a playlist (browse VL+id) or a mix
// (next RD+id) to tracks, up to limit.
func (y *YouTubeResolver) fetchPlaylist(ctx context.Context, playlistID string, limit int) ([]Track, error) {
	if strings.HasPrefix(playlistID, "RD") {
		payload := map[string]any{
			"context": map[string]any{"client": map[string]any{
				"clientName": innerTubeWeb, "clientVersion": innerTubeWebVer,
			}},
			"playlistId": playlistID,
		}
		var result map[string]any
		if err := y.callInnerTube(ctx, "next", innerTubeWeb, innerTubeWebVer, payload, &result); err != nil {
			return nil, err
		}
		items, ok := dig(result, "contents", "twoColumnWatchNextResults", "playlist", "playlist", "contents").([]any)
		if !ok {
			return nil, engineUnavailable(SourceYouTube, "mix contents not found for %s", playlistID)
		}
		var tracks []Track
		for _, item := range items {
			if limit > 0 && len(tracks) >= limit {
				break
			}
			vid, ok := dig(item, "playlistPanelVideoRenderer").(map[string]any)
			if !ok {
				continue
			}
			id, _ := vid["videoId"].(string)
			if id == "" {
				continue
			}
			tracks = append(tracks, Track{
				ID: id, Title: extractText(dig(vid, "title")),
				URL:         "https://www.youtube.com/watch?v=" + id,
				Thumbnail:   thumbnailURL(vid),
				DurationSec: int64(ParseDuration(extractText(dig(vid, "lengthText")))),
				Source:      string(SourceYouTube),
				DurationStr: FormatDurationStr(ParseDuration(extractText(dig(vid, "lengthText"))), false),
			})
		}
		return tracks, nil
	}
	browseID := playlistID
	if !strings.HasPrefix(browseID, "VL") {
		browseID = "VL" + playlistID
	}
	payload := map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName": innerTubeWeb, "clientVersion": innerTubeWebVer,
		}},
		"browseId": browseID,
	}
	var result map[string]any
	if err := y.callInnerTube(ctx, "browse", innerTubeWeb, innerTubeWebVer, payload, &result); err != nil {
		return nil, err
	}
	var tracks []Track
	parseVideoNodes(result, &tracks, limit)
	return tracks, nil
}

// resolveViaDaemon is the warm yt-dlp fallback: one JSON-RPC extract
// over the persistent daemon (no fork). Used only when the native
// player call cannot produce a playable track. The video's PO token
// rides along as params.po_token ("android_vr.player+<token>") so the
// daemon's android_vr client can present it on its own player request; a
// missing sidecar just means a tokenless extract, as before.
func (y *YouTubeResolver) resolveViaDaemon(ctx context.Context, videoID string) (Track, error) {
	token, _ := y.pot.Token(ctx, videoID)
	poToken := ""
	if token != "" {
		poToken = pot.FormatPlayer(token)
	}
	info, err := y.ytdlp.ExtractWithPoToken(ctx, "https://www.youtube.com/watch?v="+videoID, poToken)
	if err != nil {
		if poToken != "" && isPoTokenFailure(err) {
			y.pot.RecordForbidden(videoID, "ytdlp_daemon", poFailureKind(err))
		}
		return Track{}, err
	}
	return trackFromYtDlpInfo(info, videoID), nil
}

// searchViaDaemon is the warm yt-dlp fallback for search: runs
// ytsearch1:<query> over the persistent daemon. Used when InnerTube
// search fails or is throttled. No PO token rides here: a player
// token is bound to a video id and there is no video id yet at
// search time.
func (y *YouTubeResolver) searchViaDaemon(ctx context.Context, query string) (Track, error) {
	if y.ytdlp == nil {
		return Track{}, engineUnavailable(SourceYouTube, "yt-dlp daemon is not configured")
	}
	info, err := y.ytdlp.Extract(ctx, "ytsearch1:"+query)
	if err != nil {
		return Track{}, err
	}
	if entries, ok := info["entries"].([]any); ok && len(entries) > 0 {
		if first, ok := entries[0].(map[string]any); ok {
			vid, _ := first["id"].(string)
			return trackFromYtDlpInfo(first, vid), nil
		}
	}
	return trackFromYtDlpInfo(info, ""), nil
}

// Download downloads a YouTube track via the warm daemon (bestaudio,
// extracted to mp3) into destDir. The video's PO token rides along
// as params.po_token when the track id is a YouTube video id; a
// missing sidecar just means a tokenless download, as before.
func (y *YouTubeResolver) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	if y.ytdlp == nil {
		return DownloadResult{}, engineUnavailable(SourceYouTube, "yt-dlp daemon is not configured; cannot download YouTube track %s", track.ID)
	}
	var poToken string
	if bareVideoIDRe.MatchString(track.ID) {
		if token, err := y.pot.Token(ctx, track.ID); err == nil && token != "" {
			poToken = pot.FormatPlayer(token)
		}
	}
	return downloadViaDaemonWithPoToken(ctx, y.ytdlp, track, destDir, onProgress, poToken)
}

// callInnerTube POSTs one InnerTube call (YukkiMusic-Go callInnerTube,
// ParvatiMusic call_innertube): POST
// https://m.youtube.com/youtubei/v1/<endpoint>?key=<key> with the
// client context in the body.
func (y *YouTubeResolver) callInnerTube(ctx context.Context, endpoint, clientName, clientVersion string, payload map[string]any, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/youtubei/v1/%s?key=%s", innerTubeBase, endpoint, innerTubeKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if clientName == innerTubeWeb {
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
		req.Header.Set("Origin", "https://www.youtube.com")
		req.Header.Set("Referer", "https://www.youtube.com/")
	} else {
		req.Header.Set("User-Agent", innerTubeUA)
	}
	resp, err := httpClient(30 * time.Second).Do(req)
	if err != nil {
		return fmt.Errorf("innertube %s request failed: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("innertube %s error: HTTP %d", endpoint, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

// trackFromPlayer builds a Track from an ANDROID_VR/ANDROID player
// response: videoDetails for metadata, streamingData.adaptiveFormats
// for the audio URL (itag 251 Opus first, then 140 AAC).
func trackFromPlayer(result map[string]any, videoID string) (Track, error) {
	details, ok := dig(result, "videoDetails").(map[string]any)
	if !ok {
		return Track{}, engineUnavailable(SourceYouTube, "videoDetails not found for %s", videoID)
	}
	id, _ := details["videoId"].(string)
	if id == "" {
		id = videoID
	}
	title, _ := details["title"].(string)
	duration := ParseDuration(details["lengthSeconds"])
	streamURL := pickAdaptiveAudioURL(result)
	t := Track{
		ID: id, Title: title, Source: string(SourceYouTube),
		URL:         "https://www.youtube.com/watch?v=" + id,
		DurationSec: int64(duration),
		Thumbnail:   thumbnailURL(result),
		StreamURL:   streamURL,
		DurationStr: FormatDurationStr(duration, false),
	}
	if uploader, _ := details["author"].(string); uploader != "" {
		t.Uploader = strptr(uploader)
	}
	if views, ok := details["viewCount"].(string); ok {
		if n, err := strconv.ParseInt(views, 10, 64); err == nil {
			t.Views = intptr(n)
		}
	}
	if title == "" {
		return Track{}, engineUnavailable(SourceYouTube, "video %s: empty title in player response", videoID)
	}
	if streamURL == "" {
		return Track{}, engineUnavailable(SourceYouTube, "video %s: no direct adaptive audio URL (itag 251/140 absent or signature-ciphered)", videoID)
	}
	return t, nil
}

// pickAdaptiveAudioURL selects the audio stream URL from
// streamingData.adaptiveFormats: itag 251 (Opus) first, then 140
// (AAC). Formats with only a signatureCipher and no direct URL are
// skipped — they need the yt-dlp daemon.
func pickAdaptiveAudioURL(result map[string]any) string {
	formats, ok := dig(result, "streamingData", "adaptiveFormats").([]any)
	if !ok {
		return ""
	}
	byItag := map[int64]string{}
	for _, f := range formats {
		fm, ok := f.(map[string]any)
		if !ok {
			continue
		}
		itag := int64(0)
		switch v := fm["itag"].(type) {
		case float64:
			itag = int64(v)
		case json.Number:
			itag, _ = v.Int64()
		}
		url, _ := fm["url"].(string)
		if url == "" {
			continue
		}
		byItag[itag] = url
	}
	if u := byItag[251]; u != "" {
		return u
	}
	return byItag[140]
}

// trackFromYtDlpInfo maps a yt-dlp -J info dict to a Track (daemon
// fallback path). Duration/views/uploader follow the vc-ts
// enrichYtIPC3 mapping.
func trackFromYtDlpInfo(info map[string]any, videoID string) Track {
	id, _ := info["id"].(string)
	if id == "" {
		id = videoID
	}
	title, _ := info["title"].(string)
	if title == "" {
		title = "YouTube Track"
	}
	duration := ParseDuration(info["duration"])
	t := Track{
		ID: id, Title: title, Source: string(SourceYouTube),
		URL:         "https://www.youtube.com/watch?v=" + id,
		DurationSec: int64(duration),
		DurationStr: FormatDurationStr(duration, false),
	}
	// Prefer an explicitly audio-only format. yt-dlp may put a selected
	// audio+video aggregate in info.url even when adaptive audio formats
	// are also present; feeding that URL to the audio decoder is invalid.
	if formats, ok := info["formats"].([]any); ok {
		t.StreamURL = pickYtDlpAudioURL(formats)
	}
	if t.StreamURL == "" {
		if u, _ := info["url"].(string); u != "" {
			acodec, _ := info["acodec"].(string)
			vcodec, _ := info["vcodec"].(string)
			if acodec != "" && acodec != "none" && (vcodec == "" || vcodec == "none") {
				t.StreamURL = u
			}
		}
	}
	if thumb, _ := info["thumbnail"].(string); thumb != "" {
		t.Thumbnail = thumb
	}
	if up, _ := info["uploader"].(string); up != "" {
		t.Uploader = strptr(up)
	} else if ch, _ := info["channel"].(string); ch != "" {
		t.Uploader = strptr(ch)
	}
	if vc, ok := info["view_count"].(float64); ok && vc > 0 {
		t.Views = intptr(int64(vc))
	}
	if ud, _ := info["upload_date"].(string); ud != "" && len(ud) == 8 {
		t.UploadTime = strptr(ud[:4] + "-" + ud[4:6] + "-" + ud[6:8])
	}
	if live, _ := info["is_live"].(bool); live {
		t.IsLive = true
		t.DurationStr = FormatDurationStr(duration, true)
	}
	return t
}

// pickYtDlpAudioURL picks the best audio-only format URL from a
// yt-dlp formats list: Opus itag 251 first, then AAC 140, then the
// highest-bitrate audio-only format.
func pickYtDlpAudioURL(formats []any) string {
	best := ""
	bestAbr := -1.0
	for _, f := range formats {
		fm, ok := f.(map[string]any)
		if !ok {
			continue
		}
		acodec, _ := fm["acodec"].(string)
		vcodec, _ := fm["vcodec"].(string)
		url, _ := fm["url"].(string)
		if url == "" || acodec == "none" || acodec == "" || (vcodec != "" && vcodec != "none") {
			continue
		}
		fid, _ := fm["format_id"].(string)
		itag := int64(0)
		if v, ok := fm["itag"].(float64); ok {
			itag = int64(v)
		}
		if fid == "251" || itag == 251 {
			return url
		}
		if fid == "140" || itag == 140 {
			best = url
			bestAbr = 1 << 30
			continue
		}
		abr, _ := fm["abr"].(float64)
		if abr > bestAbr {
			bestAbr = abr
			best = url
		}
	}
	return best
}

// parseVideoNodes walks an InnerTube response tree collecting
// videoRenderer (or playlistVideoRenderer) nodes into tracks,
// skipping items without a duration (live/upcoming videos have no
// lengthText — YukkiMusic-Go parseNodes does the same).
func parseVideoNodes(node any, tracks *[]Track, limit int) {
	if limit > 0 && len(*tracks) >= limit {
		return
	}
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			parseVideoNodes(item, tracks, limit)
			if limit > 0 && len(*tracks) >= limit {
				return
			}
		}
	case map[string]any:
		for _, key := range []string{"videoRenderer", "playlistVideoRenderer", "compactVideoRenderer"} {
			if vid, ok := v[key].(map[string]any); ok {
				id, _ := vid["videoId"].(string)
				if id == "" {
					return
				}
				durationText := extractText(dig(vid, "lengthText"))
				if durationText == "" {
					return // live / upcoming: no duration
				}
				title := extractText(dig(vid, "title"))
				if title == "" {
					title = "YouTube Track"
				}
				duration := ParseDuration(durationText)
				t := Track{
					ID: id, Title: title, Source: string(SourceYouTube),
					URL:         "https://www.youtube.com/watch?v=" + id,
					Thumbnail:   thumbnailURL(vid),
					DurationSec: int64(duration),
					DurationStr: FormatDurationStr(duration, false),
				}
				*tracks = append(*tracks, t)
				return
			}
		}
		for _, val := range v {
			parseVideoNodes(val, tracks, limit)
			if limit > 0 && len(*tracks) >= limit {
				return
			}
		}
	}
}

// dig walks a decoded-JSON tree by keys, returning nil when any step
// is missing or of the wrong shape.
func dig(node any, keys ...string) any {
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

// extractText joins the runs[].text of an InnerTube text object.
func extractText(node any) string {
	m, ok := node.(map[string]any)
	if !ok {
		if s, ok := node.(string); ok {
			return s
		}
		return ""
	}
	if s, ok := m["simpleText"].(string); ok {
		return s
	}
	runs, ok := m["runs"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, r := range runs {
		if rm, ok := r.(map[string]any); ok {
			if t, ok := rm["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

// thumbnailURL returns the last (largest) thumbnail URL in a node.
func thumbnailURL(node map[string]any) string {
	thumbs, ok := dig(node, "thumbnail", "thumbnails").([]any)
	if !ok {
		thumbs, ok = dig(node, "videoDetails", "thumbnail", "thumbnails").([]any)
	}
	if !ok || len(thumbs) == 0 {
		return ""
	}
	last, ok := thumbs[len(thumbs)-1].(map[string]any)
	if !ok {
		return ""
	}
	u, _ := last["url"].(string)
	return u
}

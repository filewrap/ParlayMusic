// Package resolver implements the native in-process track resolvers of
// the unified Go backend (FINAL-ARCHITECTURE.md §1.3 Part 2, §9 Phase 3).
//
// One Resolver per source, ported from the in-tree services and the refs
// named in BENCHMARKS.md §2 (the LOCKED fastest-resolution strategy per
// source). No subprocess is spawned on any primary path: the only
// subprocess in the whole package is the single persistent yt-dlp daemon
// (scripts/yt_dlp_worker.py), started once at backend boot and spoken to
// over stdin/stdout JSON-RPC lines; it is the fallback when native
// InnerTube hits an age-gated or signature-ciphered edge case.
//
// Every key-gated path fails honestly: when a credential, cookie or
// server is missing the error names exactly what is missing
// (ErrMissingCredential, code "engine_unavailable") and no fake track
// is ever returned. Live tests are gated on PARLAY_LIVE_TEST=1; without
// it only pure unit tests run.
package resolver

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/pot"
)

// Track is the shared contract Track (contracts/ipc.json v0.3.1).
type Track = model.Track

// Source identifies a resolver. Values match contracts/ipc.json
// Track.source plus the internal "soulseek"/"tiktok"/"lemonic" lanes.
type Source string

const (
	SourceYouTube   Source = "youtube"
	SourceSpotify   Source = "spotify"
	SourceNetEase   Source = "netease"
	SourceDeezer    Source = "deezer"
	SourceJioSaavn  Source = "jiosaavn"
	SourceTikTok    Source = "tiktok"
	SourceNavidrome Source = "navidrome"
	SourceSoulseek  Source = "soulseek"
	SourceRadio     Source = "radio"
	SourceLyrics    Source = "lyrics"
)

// Resolver resolves one query (URL, id or free text) to a playable
// track and searches a source for metadata lists.
type Resolver interface {
	// Source is the contracts/ipc.json source name this resolver serves.
	Source() Source
	// Resolve returns the single best track for query, with StreamURL
	// set whenever the source can supply a playable URL directly.
	// A Spotify resolve returns metadata only (StreamURL empty) unless
	// the implementation routes audio through the YouTube ladder.
	Resolve(ctx context.Context, query string) (Track, error)
	// Search returns up to limit metadata matches for a free-text query.
	Search(ctx context.Context, query string, limit int) ([]Track, error)
}

// Downloader downloads a resolved track to a file under destDir.
type Downloader interface {
	// Download fetches track to destDir and reports progress through
	// onProgress (nil allowed). It returns the file path, the track
	// (with any fields learned during download filled in) and a run id
	// for download.progress lookups.
	Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error)
}

// DownloadResult is the download.* response shape (contracts/ipc.json).
type DownloadResult struct {
	FilePath  string `json:"file_path"`
	Track     Track  `json:"track"`
	RunID     string `json:"run_id"`
	Oversize  bool   `json:"oversize,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Peer      string `json:"peer,omitempty"`
	Format    string `json:"format,omitempty"`
}

// Progress is one download.progress snapshot (contracts/ipc.json
// download.progress). Phase mirrors the contract enum.
type Progress struct {
	RunID            string  `json:"run_id"`
	Percentage       float64 `json:"percentage"`
	DoneBytes        int64   `json:"done_bytes"`
	TotalBytes       *int64  `json:"total_bytes"`
	SpeedBytesPerSec float64 `json:"speed_bytes_per_sec"`
	ETASeconds       *int64  `json:"eta_sec"`
	ElapsedSeconds   float64 `json:"elapsed_sec"`
	Phase            string  `json:"phase"` // searching|downloading|uploading|done|failed
}

// ProgressFunc receives progress snapshots during a download.
type ProgressFunc func(Progress)

// ErrMissingCredential marks a key-gated path whose credential,
// cookie or server is absent. It maps to the contract's
// "engine_unavailable" code; Error() names the missing thing.
type ErrMissingCredential struct {
	Source  Source
	Missing string // env var / cookie / server that is absent
	Detail  string
}

func (e *ErrMissingCredential) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s not set: %s", e.Source, e.Missing, e.Detail)
	}
	return fmt.Sprintf("%s: %s not set", e.Source, e.Missing)
}

// IsMissingCredential reports whether err is (or wraps) an
// ErrMissingCredential.
func IsMissingCredential(err error) bool {
	var m *ErrMissingCredential
	return errors.As(err, &m)
}

// EngineUnavailable is a non-credential availability failure
// (upstream down, unparseable response). It also maps to
// "engine_unavailable".
type EngineUnavailable struct {
	Source Source
	Why    string
}

func (e *EngineUnavailable) Error() string {
	return fmt.Sprintf("%s unavailable: %s", e.Source, e.Why)
}

func engineUnavailable(source Source, format string, args ...any) error {
	return &EngineUnavailable{Source: source, Why: fmt.Sprintf(format, args...)}
}

// Registry holds one Resolver per source plus the downloaders.
type Registry struct {
	resolvers   map[Source]Resolver
	downloaders map[Source]Downloader
	ytdlp       *YtDlpClient
	cache       *Cache
	// Typed handles for the resolvers Configure() wires [backend]
	// values into (Q10); the map above is the dispatch table.
	healthMu sync.Mutex
	health   map[Source]*sourceHealth
	// inflight coalesces concurrent identical resolves
	// (singleflight, TODO1-B C2): one ladder run, many waiters.
	inflightMu sync.Mutex
	inflight   map[string]*resolveCall
	youtube    *YouTubeResolver
	deezer     *DeezerResolver
	navidrome  *NavidromeResolver
	soulseek   *SoulseekResolver
	netease    *NetEaseResolver
}

// NewRegistry builds the full resolver set. The yt-dlp daemon client
// is created lazily: the daemon process itself only starts on first
// use (YouTube fallback or TikTok metadata), never at construction.
func NewRegistry() *Registry {
	r := &Registry{
		resolvers:   map[Source]Resolver{},
		downloaders: map[Source]Downloader{},
		inflight:    map[string]*resolveCall{},
	}
	r.ytdlp = NewYtDlpClient()
	yt := NewYouTubeResolver(r.ytdlp)
	pub := NewPublicResolver()
	yt.public = pub
	js := NewJioSaavnResolver()
	dz := NewDeezerResolver()
	ne := NewNetEaseResolver()
	sp := NewSpotifyResolver(yt)
	tt := NewTikTokResolver(r.ytdlp)
	nv := NewNavidromeResolver()
	sl := NewSoulseekResolver()
	rd := NewRadioResolver()
	r.youtube = yt
	r.deezer = dz
	r.navidrome = nv
	r.soulseek = sl
	r.netease = ne
	sc := NewSoundCloudResolver(r.ytdlp)
	ap := NewAppleResolver(r.ytdlp)
	td := NewTidalResolver()
	sh := NewShazamResolver(ap)
	m3 := NewM3U8Resolver()
	for _, res := range []Resolver{yt, js, dz, ne, sp, tt, nv, sl, rd, pub, sc, ap, td, sh, m3} {
		r.resolvers[res.Source()] = res
	}
	for src, dl := range map[Source]Downloader{
		SourceYouTube:    yt,
		SourceJioSaavn:   js,
		SourceDeezer:     dz,
		SourceNetEase:    ne,
		SourceSpotify:    sp,
		SourceTikTok:     tt,
		SourceNavidrome:  nv,
		SourceSoulseek:   sl,
		SourcePublic:     pub,
		SourceSoundCloud: sc,
		SourceApple:      ap,
		SourceTidal:      td,
		SourceShazam:     sh,
		SourceM3U8:       m3,
	} {
		r.downloaders[src] = dl
	}
	return r
}

// YtDlp returns the shared persistent yt-dlp daemon client.
func (r *Registry) YtDlp() *YtDlpClient { return r.ytdlp }

// Soulseek returns the Soulseek resolver (album folder phase,
// lossy gate, PM chat — TODO1 group C).
func (r *Registry) Soulseek() *SoulseekResolver { return r.soulseek }

// POStatus returns the PO-token health snapshot (po.status IPC
// action) from the YouTube resolver's shared pot client — the
// same client every resolve mints through, so the ages/counts
// are the live ones, not a second client's empty cache.
func (r *Registry) POStatus(ctx context.Context) pot.Status {
	return r.youtube.POStatus(ctx)
}

// --- Source health memory ---
// Free-text ladder used to repeat the full failure chain every
// play (YouTube bot-check -> JioSaavn 404 -> NetEase, ~9s wasted,
// 2026-12-11). Health persists per source: last success tried
// first, failures backed off 30m then re-probed. Persisted to
// $PARLAY_DATA_DIR/source-health.json so restarts keep it.
type sourceHealth struct {
	Successes   int64 `json:"successes"`
	Failures    int64 `json:"failures"`
	LastSuccess int64 `json:"last_success_unix"`
	LastFailure int64 `json:"last_failure_unix"`
}

const sourceBackoff = 30 * time.Minute

func (r *Registry) healthPath() string {
	dir := os.Getenv("PARLAY_DATA_DIR")
	if dir == "" {
		dir = "data"
	}
	return filepath.Join(dir, "source-health.json")
}

func (r *Registry) loadHealth() {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	if r.health != nil {
		return
	}
	r.health = map[Source]*sourceHealth{}
	if data, err := os.ReadFile(r.healthPath()); err == nil {
		_ = json.Unmarshal(data, &r.health)
	}
}

func (r *Registry) recordHealth(src Source, ok bool) {
	r.loadHealth()
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	h := r.health[src]
	if h == nil {
		h = &sourceHealth{}
		r.health[src] = h
	}
	if ok {
		h.Successes++
		h.LastSuccess = time.Now().Unix()
	} else {
		h.Failures++
		h.LastFailure = time.Now().Unix()
	}
	if data, err := json.Marshal(r.health); err == nil {
		_ = os.MkdirAll(filepath.Dir(r.healthPath()), 0o755)
		_ = os.WriteFile(r.healthPath(), data, 0o644)
	}
}

// ladderOrder sorts free-text sources: backed-off (failed within
// TTL and no success since) last, then most recent success first.
// Default preference jiosaavn > netease > deezer > youtube breaks
// ties (Hindi catalogue + no bot-check first).
func (r *Registry) ladderOrder() []Source {
	r.loadHealth()
	def := []Source{SourceJioSaavn, SourceNetEase, SourceDeezer, SourceYouTube}
	rank := map[Source]int{}
	for i, s := range def {
		rank[s] = i
	}
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	now := time.Now().Unix()
	backedOff := func(src Source) bool {
		h := r.health[src]
		return h != nil && h.LastFailure > h.LastSuccess &&
			now-h.LastFailure < int64(sourceBackoff.Seconds())
	}
	sort.SliceStable(def, func(i, j int) bool {
		bi, bj := backedOff(def[i]), backedOff(def[j])
		if bi != bj {
			return bj
		}
		hi, hj := r.health[def[i]], r.health[def[j]]
		var si, sj int64
		if hi != nil {
			si = hi.LastSuccess
		}
		if hj != nil {
			sj = hj.LastSuccess
		}
		if si != sj {
			return si > sj
		}
		return rank[def[i]] < rank[def[j]]
	})
	return def
}

// SetCache installs the TTL-aware resolved-track cache (nil
// disables caching). main.go installs it once at boot, after the
// store opens; a Registry without a cache resolves every query
// live, exactly as Phase 3 did.
func (r *Registry) SetCache(c *Cache) { r.cache = c }

// Resolve dispatches a play query to the right resolver by shape,
// mirroring vc-rust classify_query_source plus the source-prefixed
// lanes (jsvn:, netease:, deezer:, tiktok:, radio:, soulseek:):
//
//	YouTube URL/id  -> youtube
//	Spotify URL/id  -> spotify (metadata + YouTube ladder audio)
//	JioSaavn id/url -> jiosaavn
//	Deezer URL      -> deezer
//	NetEase URL/id  -> netease
//	TikTok URL      -> tiktok
//	Navidrome id    -> navidrome (navidrome:<id>)
//	radio:<ref>     -> radio (station id/name or raw stream URL)
//	soulseek:<query>-> soulseek
//	anything else   -> youtube search
//
// When a cache is installed, a direct query (URL or id) checks it
// first: a hit returns the cached track without touching the
// network, and a miss stores the resolved track afterwards (only
// cacheable entries — resolved stream URLs with a known expiry).
// Free-text queries skip the lookup (no stable key) but still
// store their result under the resolved track's key.
type resolveCall struct {
	done  chan struct{}
	track Track
	err   error
}

// Resolve coalesces concurrent identical queries (singleflight)
// and serves fresh negative-cache failures without re-running
// the ladder; the work itself is resolveOnce.
func (r *Registry) Resolve(ctx context.Context, query string) (Track, error) {
	key := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	r.inflightMu.Lock()
	if r.inflight == nil {
		r.inflight = map[string]*resolveCall{}
	}
	if call, ok := r.inflight[key]; ok {
		r.inflightMu.Unlock()
		select {
		case <-call.done:
			return call.track, call.err
		case <-ctx.Done():
			return Track{}, ctx.Err()
		}
	}
	call := &resolveCall{done: make(chan struct{})}
	r.inflight[key] = call
	r.inflightMu.Unlock()
	defer func() {
		r.inflightMu.Lock()
		delete(r.inflight, key)
		r.inflightMu.Unlock()
		close(call.done)
	}()
	if r.cache != nil {
		if msg, hit := r.cache.GetNegative(query); hit {
			call.err = engineUnavailable(ClassifyQuery(query), "cached resolve failure: %s", msg)
			return Track{}, call.err
		}
	}
	call.track, call.err = r.resolveOnce(ctx, query)
	if r.cache != nil {
		if call.err != nil {
			if ttl := negativeTTLFor(call.err); ttl > 0 {
				r.cache.PutNegative(query, call.err, ttl)
			}
		} else {
			r.cache.ClearNegative(query)
		}
	}
	return call.track, call.err
}

func (r *Registry) resolveOnce(ctx context.Context, query string) (Track, error) {
	start := time.Now()
	if r.cache != nil {
		if track, hit := r.cache.GetQuery(query); hit {
			log.Printf("cache hit: query %q -> track %s (%s), no refetch", query, track.ID, track.Source)
			LogResolve(ClassifyQuery(query), start, nil)
			return track, nil
		}
		if key, ok := CacheKeyForQuery(query); ok {
			if track, hit := r.cache.Get(key); hit {
				LogResolve(ClassifyQuery(query), start, nil)
				return track, nil
			}
		}
	}
	src := ClassifyQuery(query)
	if src == SourceYouTube && ExtractYouTubeID(query) == "" &&
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "youtube:") {
		return r.ladderResolve(ctx, query, start)
	}
	res, err := r.ResolverFor(src)
	if err != nil {
		LogResolve(src, start, err)
		return Track{}, err
	}
	track, err := res.Resolve(ctx, query)
	if err == nil && track.StreamURL == "" && track.Title != "" &&
		(src == SourceApple || src == SourceSpotify ||
			src == SourceTidal || src == SourceShazam) {
		// Metadata-only source (Apple/Tidal DRM, Spotify, Shazam
		// via Apple): play the same song through the ladder.
		q := strings.TrimSpace(track.Artist + " " + track.Title)
		log.Printf("resolve: %s metadata %q, laddering", src, q)
		return r.ladderResolve(ctx, q, start)
	}
	r.recordHealth(src, err == nil && track.StreamURL != "")
	if err == nil && r.cache != nil {
		r.cache.PutQuery(query, track)
	}
	LogResolve(src, start, err)
	return track, err
}

// ladderResolve resolves free text across sources IN PARALLEL
// (2026-12-12 speed order): every ladder source starts at once
// with its own timeout (NetEase no-URL stalls capped at 6s, never
// serial-blocking), preference order decides among successes —
// a preferred source gets a short grace window, then the first
// verified success wins. SoundCloud joins as last lane.
// IsPreviewURL reports a 30s preview stream (Deezer without ARL).
// A preview must never win over a full-track source.
func IsPreviewURL(u string) bool {
	return strings.Contains(u, "cdnt-preview") ||
		(strings.Contains(u, "dzcdn.net") && strings.Contains(u, "preview"))
}

// LadderFallback re-resolves title/artist through the ladder
// excluding the source that just failed to bind.
func (r *Registry) LadderFallback(ctx context.Context, query string, exclude Source) (Track, error) {
	return r.ladderResolveExcluding(ctx, query, time.Now(), exclude)
}

func (r *Registry) ladderResolve(ctx context.Context, query string, start time.Time) (Track, error) {
	return r.ladderResolveExcluding(ctx, query, start, "")
}

func (r *Registry) ladderResolveExcluding(ctx context.Context, query string, start time.Time, exclude Source) (Track, error) {
	order := append(r.ladderOrder(), SourceSoundCloud)
	if exclude != "" {
		filtered := order[:0]
		for _, src := range order {
			if src != exclude {
				filtered = append(filtered, src)
			}
		}
		order = filtered
	}
	type result struct {
		src   Source
		track Track
		err   error
	}
	results := make(chan result, len(order))
	for _, alt := range order {
		ares, aerr := r.ResolverFor(alt)
		if aerr != nil {
			continue
		}
		go func(alt Source, ares Resolver) {
			timeout := 20 * time.Second
			if alt == SourceNetEase {
				timeout = 6 * time.Second
			}
			if alt == SourceYouTube {
				timeout = 10 * time.Second // yt-dlp daemon must not stall ladder
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			atrack, aerr := ares.Resolve(cctx, query)
			if aerr == nil && (atrack.StreamURL == "" ||
				!verifyStreamURL(cctx, atrack.StreamURL)) {
				aerr = fmt.Errorf("%s stream did not serve bytes", alt)
			}
			results <- result{alt, atrack, aerr}
		}(alt, ares)
	}
	rank := map[Source]int{}
	for i, s := range order {
		rank[s] = i
	}
	var best *result
	bestScore := -1.0
	var previewBest *result
	var lastErr error
	pending := len(order)
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	grace := time.NewTimer(25 * time.Second)
	defer grace.Stop()
	for pending > 0 {
		select {
		case res := <-results:
			pending--
			r.recordHealth(res.src, res.err == nil)
			if res.err != nil {
				lastErr = res.err
				log.Printf("resolve: %s ladder failed for %q: %v", res.src, query, res.err)
				continue
			}
			log.Printf("resolve: %s ladder ok for %q (%dms)", res.src, query, time.Since(start).Milliseconds())
			if IsPreviewURL(res.track.StreamURL) {
				// 30s preview: fallback only, never wins while
				// full-track sources are still pending.
				cp := res
				previewBest = &cp
				continue
			}
			// Cross-source scoring (S1): match quality first,
			// source preference as a small tiebreak, so an
			// exact recording elsewhere beats a wrong
			// live/remix from the preferred source.
			score := ScoreTrack(query, res.track) - float64(rank[res.src])*0.03
			if best == nil || score > bestScore {
				cp := res
				best = &cp
				bestScore = score
			}
			if bestScore >= 0.92 && rank[best.src] == 0 {
				pending = 0 // exact match from top preference
				break
			}
			// Grace: give preferred sources 1.5s more, then win.
			if !grace.Stop() {
				select {
				case <-grace.C:
				default:
				}
			}
			grace.Reset(1500 * time.Millisecond)
		case <-grace.C:
			if best != nil {
				pending = 0
			}
		case <-deadline.C:
			pending = 0
		}
	}
	if best == nil {
		best = previewBest // every full-track source failed
	}
	if best != nil {
		if r.cache != nil && !IsPreviewURL(best.track.StreamURL) {
			r.cache.PutQuery(query, best.track)
		}
		LogResolve(best.src, start, nil)
		return best.track, nil
	}
	LogResolve(SourceYouTube, start, lastErr)
	return Track{}, lastErr
}

// Invalidate drops a track's cache entry (stale URL bind failure;
// next play re-resolves through the ladder).
func (r *Registry) Invalidate(track Track) {
	if r.cache != nil {
		r.cache.InvalidateTrack(track)
		r.cache.DeleteTrack(track)
	}
}

// ResolveTrack re-resolves a known track (the prefetch path): the
// cache is checked first, and on a miss the track is re-resolved
// from its own URL / source-prefixed id, which yields a fresh
// stream URL when the queued copy has expired. A track with no
// re-resolvable form (soulseek, radio, file) is an honest error.
func (r *Registry) ResolveTrack(ctx context.Context, track Track) (Track, error) {
	if r.cache != nil {
		if t, hit := r.cache.Get(CacheKeyForTrack(track)); hit {
			return t, nil
		}
	}
	q, err := resolveQueryFor(track)
	if err != nil {
		return Track{}, err
	}
	return r.Resolve(ctx, q)
}

// Close stops the persistent yt-dlp daemon if it was started.
func (r *Registry) Close() error {
	if r.ytdlp != nil {
		return r.ytdlp.Close()
	}
	return nil
}

// ResolverFor returns the resolver for a source, or an honest error.
func (r *Registry) ResolverFor(src Source) (Resolver, error) {
	res, ok := r.resolvers[src]
	if !ok {
		return nil, engineUnavailable(src, "no resolver registered for source %q", src)
	}
	return res, nil
}

// Search dispatches a search to one source (or all resolvers that
// support free-text search when source is empty).
func (r *Registry) Search(ctx context.Context, source Source, query string, limit int) ([]Track, error) {
	if source != "" {
		res, err := r.ResolverFor(source)
		if err != nil {
			return nil, err
		}
		return res.Search(ctx, query, limit)
	}
	var out []Track
	var errs []string
	for _, src := range []Source{SourceYouTube, SourceJioSaavn, SourceDeezer, SourceNetEase, SourceSpotify, SourceNavidrome, SourceSoulseek} {
		res := r.resolvers[src]
		if res == nil {
			continue
		}
		tracks, err := res.Search(ctx, query, limit)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", src, err))
			continue
		}
		out = append(out, tracks...)
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, engineUnavailable("", "search failed on all sources: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

// Download downloads a resolved track with the downloader for its
// source. Radio tracks have no file to download (the URL is the
// live stream) and return an honest error.
func (r *Registry) Download(ctx context.Context, track Track, destDir string, onProgress ProgressFunc) (DownloadResult, error) {
	if track.Source == string(SourceRadio) {
		return DownloadResult{}, engineUnavailable(SourceRadio, "radio is a live stream, there is no file to download")
	}
	dl, ok := r.downloaders[Source(track.Source)]
	if !ok {
		return DownloadResult{}, engineUnavailable(Source(track.Source), "no downloader for source %q", track.Source)
	}
	if destDir == "" {
		destDir = DefaultDownloadDir()
	}
	return dl.Download(ctx, track, destDir, onProgress)
}

// ClassifyQuery returns the source a play query belongs to, by shape
// only (no network). Free text classifies as YouTube search.
func ClassifyQuery(query string) Source {
	q := strings.TrimSpace(query)
	lower := strings.ToLower(q)
	for _, p := range []struct {
		prefix string
		src    Source
	}{
		{"jsvn:", SourceJioSaavn},
		{"jiosaavn:", SourceJioSaavn},
		{"netease:", SourceNetEase},
		{"deezer:", SourceDeezer},
		{"tiktok:", SourceTikTok},
		{"navidrome:", SourceNavidrome},
		{"radio:", SourceRadio},
		{"soulseek:", SourceSoulseek},
		{"spotify:", SourceSpotify},
		{"youtube:", SourceYouTube},
		{"public:", SourcePublic},
		{"invidious:", SourcePublic},
		{"piped:", SourcePublic},
	} {
		if strings.HasPrefix(lower, p.prefix) {
			return p.src
		}
	}
	if ExtractYouTubeID(q) != "" {
		return SourceYouTube
	}
	if ExtractSpotifyID(q) != "" || IsSpotifyLink(q) {
		return SourceSpotify
	}
	if ExtractDeezerURL(q) != "" {
		return SourceDeezer
	}
	if ExtractNetEaseID(q) != 0 {
		return SourceNetEase
	}
	if ParseTikTokURL(q) != "" {
		return SourceTikTok
	}
	if soundCloudURLRe.FindString(q) != "" || strings.HasPrefix(lower, "soundcloud:") {
		return SourceSoundCloud
	}
	if appleURLRe.FindString(q) != "" {
		return SourceApple
	}
	if tidalURLRe.FindString(q) != "" || strings.HasPrefix(lower, "tidal:") {
		return SourceTidal
	}
	if shazamURLRe.FindString(q) != "" {
		return SourceShazam
	}
	if strings.Contains(lower, ".m3u8") {
		return SourceM3U8
	}
	return SourceYouTube
}

// LogResolve emits one Phase 1 telemetry line per resolve attempt
// (success or failure), same shape as the engines:
// [telemetry] t_resolve_us=<int> source=<source> engine=go
func LogResolve(source Source, start time.Time, err error) {
	us := time.Since(start).Microseconds()
	if err != nil {
		fmt.Printf("[telemetry] t_resolve_us=%d source=%s engine=go ok=0 error=%s\n", us, source, err)
		return
	}
	fmt.Printf("[telemetry] t_resolve_us=%d source=%s engine=go ok=1\n", us, source)
}

// ParseDuration parses a duration in any shape the upstreams use:
// seconds as a number, seconds as a numeric string, or a "m:ss" /
// "h:mm:ss" clock string (jsvn-tgvc /song returns "4:28"). Returns
// integer seconds, or 0 when unparseable. Ported from vc-ts
// resolvers.js parseDuration — the old Number("4:28") bug returned
// NaN -> 0, so every JioSaavn track lost its duration; this must
// never regress to that.
func ParseDuration(value any) int {
	switch v := value.(type) {
	case nil:
		return 0
	case int:
		if v < 0 {
			return 0
		}
		return v
	case int64:
		if v < 0 {
			return 0
		}
		return int(v)
	case float64:
		if v != v || v < 0 {
			return 0
		}
		return int(v + 0.5)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseFloat(s, 64); err == nil {
			if n < 0 {
				return 0
			}
			return int(n + 0.5)
		}
		parts := strings.Split(s, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return 0
		}
		nums := make([]float64, len(parts))
		for i, p := range parts {
			n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
			if err != nil || n < 0 {
				return 0
			}
			nums[i] = n
		}
		if len(nums) == 2 {
			return int(nums[0]*60 + nums[1] + 0.5)
		}
		return int(nums[0]*3600 + nums[1]*60 + nums[2] + 0.5)
	default:
		return ParseDuration(fmt.Sprint(v))
	}
}

// FormatDurationStr renders the IPC-3 human duration — same rendering
// as vc-go / vc-ts / vc-rust / downloaders / netease-go: "M:SS" under
// an hour, "Xh Ym Zs" at/over an hour (zero parts dropped), "∞" when
// the duration is unknown or the track is live.
func FormatDurationStr(sec int, isLive bool) string {
	if isLive || sec <= 0 {
		return "∞"
	}
	if sec < 3600 {
		return fmt.Sprintf("%d:%02d", sec/60, sec%60)
	}
	out := fmt.Sprintf("%dh", sec/3600)
	if m := (sec % 3600) / 60; m > 0 {
		out += fmt.Sprintf(" %dm", m)
	}
	if s := sec % 60; s > 0 {
		out += fmt.Sprintf(" %ds", s)
	}
	return out
}

// SanitizeFilename makes a string safe as a file name: path
// separators and control characters become "_", leading/trailing
// dots and spaces are trimmed, length is capped at 150 runes.
// Ported from downloaders src/util.py sanitize_filename.
func SanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || r < 0x20 {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	s := strings.Trim(strings.TrimSpace(b.String()), ". ")
	if s == "" {
		s = "track"
	}
	if len([]rune(s)) > 150 {
		s = string([]rune(s)[:150])
	}
	return s
}

// DataDir returns the Parlay data directory: $PARLAY_DATA_DIR,
// else "data" (the repo-relative default, matching
// config.Backend.DataDir and the core's PARLAY_DATA_DIR/data —
// Q12: the old ~/.local/share/parlay fallback split resolver
// downloads away from the store, the socket and every other
// download into a second root). Download targets live under
// <PARLAY_DATA_DIR>/downloads/.
func DataDir() string {
	if d := strings.TrimSpace(os.Getenv("PARLAY_DATA_DIR")); d != "" {
		return d
	}
	return "data"
}

// DefaultDownloadDir is <PARLAY_DATA_DIR>/downloads/.
func DefaultDownloadDir() string {
	return filepath.Join(DataDir(), "downloads")
}

// NewRunID returns a 12-hex progress-run id (contracts/ipc.json
// v0.3.1: every download.* POST response carries run_id).
func NewRunID() string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	return hex.EncodeToString(sum[:])[:12]
}

// httpClient is the shared proxy-aware HTTP client for resolvers
// (http.DefaultTransport reads HTTPS_PROXY/HTTP_PROXY from the
// environment, which is how the sandbox egress proxy is honoured).
func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout}
}

// getJSON performs one GET with a JSON response, decoding into v.
// Non-200 is an error carrying the status and a short body excerpt.
func getJSON(ctx context.Context, url string, headers map[string]string, v any) error {
	return doJSON(ctx, http.MethodGet, url, nil, headers, v)
}

// doJSON performs one HTTP request with an optional JSON body and
// decodes a JSON response into v (v may be nil to skip decoding).
func doJSON(ctx context.Context, method, url string, body io.Reader, headers map[string]string, v any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Parlay/1.0")
	req.Header.Set("Accept", "application/json")
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	resp, err := httpClient(30 * time.Second).Do(req)
	if err != nil {
		return fmt.Errorf("HTTP request to %s failed: %w", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("HTTP read from %s failed: %w", url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		excerpt := strings.TrimSpace(string(data))
		if len(excerpt) > 200 {
			excerpt = excerpt[:200]
		}
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, url, excerpt)
	}
	if v == nil {
		return nil
	}
	return decodeJSON(data, v)
}

var errJSONEmpty = errors.New("empty JSON response")

// decodeJSON decodes the first JSON value in data (some upstreams
// intermittently return the same object twice concatenated; a
// streaming decoder tolerates that where Unmarshal does not).
func decodeJSON(data []byte, v any) error {
	if len(strings.TrimSpace(string(data))) == 0 {
		return errJSONEmpty
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	return dec.Decode(v)
}

// strptr returns a pointer to s (for the nullable IPC-3 fields).
func strptr(s string) *string { return &s }

// intptr returns a pointer to n.
func intptr(n int64) *int64 { return &n }

// cleanTitle unescapes the HTML entities JioSaavn/TGVCBot put in
// titles (&quot; -> ").
func cleanTitle(s string) string {
	return strings.ReplaceAll(s, "&quot;", `"`)
}

var nonWordRe = regexp.MustCompile(`[^a-z0-9]+`)

// normWords lowercases and splits text into words (LRCLib match).
func normWords(s string) []string {
	s = strings.ToLower(s)
	s = nonWordRe.ReplaceAllString(s, " ")
	return strings.Fields(s)
}

// verifyStreamURL proves a fallback stream actually serves bytes
// at sustained speed (JioSaavn CDN URLs 404 from the VPS despite
// resolving metadata, 2026-12-11; NetEase hires spool blew the
// play deadline). Range-reads 256KiB; any error = not playable.
func verifyStreamURL(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Range", "bytes=0-262143")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://music.163.com/")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK &&
		resp.StatusCode != http.StatusPartialContent {
		return false
	}
	// Sustained throughput, not first bytes: require 64KiB inside
	// the window (or a complete smaller body). A CDN that trickles
	// would stall playback mid-track.
	buf := make([]byte, 64<<10)
	n, err := io.ReadFull(resp.Body, buf)
	return n >= 64<<10 || (err == io.ErrUnexpectedEOF && n > 0)
}

// ResolveYouTubeYuki: our YouTube search finds the video id,
// Yuki streams it (Transport=youtube). Key from YUKI_KEY env.
func (r *Registry) ResolveYouTubeYuki(ctx context.Context, query string) (Track, error) {
	key := os.Getenv("YUKI_KEY")
	if key == "" {
		return Track{}, fmt.Errorf("yuki: YUKI_KEY not set")
	}
	vid := ExtractYouTubeID(query)
	var track Track
	if vid == "" {
		tracks, err := r.Search(ctx, SourceYouTube, query, 1)
		if err != nil || len(tracks) == 0 {
			return Track{}, fmt.Errorf("yuki: youtube search failed: %v", err)
		}
		track = tracks[0]
		vid = ExtractYouTubeID(track.URL)
		if vid == "" {
			vid = ExtractYouTubeID(track.ID)
		}
		if vid == "" && len(track.ID) == 11 {
			vid = track.ID
		}
	} else {
		track = Track{ID: vid, Title: query, Source: string(SourceYouTube), URL: "https://www.youtube.com/watch?v=" + vid}
	}
	if vid == "" {
		return Track{}, fmt.Errorf("yuki: no video id for %q", query)
	}
	track.Source = string(SourceYouTube)
	track.StreamURL = "https://music.yukiapi.site/stream/" + vid + "?key=" + key
	if track.ID == "" {
		track.ID = vid
	}
	return track, nil
}

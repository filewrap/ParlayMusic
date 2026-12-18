// Lyrics — combined LRCLib (from vc-ts) + NetEase synced LRC
// resolver.
//
// LRCLib (keyless): GET https://lrclib.net/api/search?q=<title
// <first artist>>. Returns plain lyrics, or synced (timestamped)
// lyrics when available. One retry on 503. A miss is reported as no
// lyrics, never invented. JioSaavn cannot supply lyric text (its
// /song payload has has_lyrics:true but lyrics:null).
//
// NetEase: GET /api/song/lyric via the absorbed netease client
// (synced LRC when the track has one). Preferred when the caller
// knows a NetEase track id, because NetEase lyrics are synced by
// construction.
package resolver

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LyricsResult is the vc.lyrics / netease.lyrics response shape
// (contracts/ipc.json).
type LyricsResult struct {
	Lyrics       string `json:"lyrics"`
	Source       string `json:"source"` // lrclib|netease|file-tag
	TrackID      string `json:"track_id"`
	Title        string `json:"title"`
	Artist       string `json:"artist"`
	Synced       bool   `json:"synced"`
	Truncated    bool   `json:"truncated"`
	Instrumental bool   `json:"instrumental,omitempty"`
}

// LyricsResolver fetches lyrics from LRCLib, with NetEase as the
// synced source when a NetEase track id is known.
type LyricsResolver struct {
	netease *NetEaseResolver
	// Cache (TODO1-B, rustify lyrics/mod.rs shape): positive
	// 24h, negative 1h (rustify's 24h negative is too long),
	// cap-bounded, singleflight per key. lrclibBase is a test seam.
	lrclibBase string
	mu         sync.Mutex
	cache      map[string]lyricsCacheEntry
	inflight   map[string]*lyricsCall
}

type lyricsCacheEntry struct {
	res     *LyricsResult
	err     error
	expires time.Time
}

type lyricsCall struct {
	done chan struct{}
	res  *LyricsResult
	err  error
}

const (
	lyricsPositiveTTL = 24 * time.Hour
	lyricsNegativeTTL = time.Hour
	lyricsCacheCap    = 500
	// lyricsConfidence is the both-field threshold (rustify:
	// title AND artist similarity >= 0.6) below which a hit is
	// rejected instead of serving another song's lyrics.
	lyricsConfidence = 0.6
)

// NewLyricsResolver builds a lyrics resolver.
func NewLyricsResolver(netease *NetEaseResolver) *LyricsResolver {
	return &LyricsResolver{
		netease:    netease,
		lrclibBase: "https://lrclib.net",
		cache:      map[string]lyricsCacheEntry{},
		inflight:   map[string]*lyricsCall{},
	}
}

// Source implements Resolver (lyrics is not a play source; this is
// only used for registry bookkeeping).
func (l *LyricsResolver) Source() Source { return SourceLyrics }

// Resolve is not a play path for lyrics.
func (l *LyricsResolver) Resolve(ctx context.Context, query string) (Track, error) {
	return Track{}, engineUnavailable(SourceLyrics, "lyrics is not a playable source; use Lyrics() instead")
}

// Search is not a play path for lyrics.
func (l *LyricsResolver) Search(ctx context.Context, query string, limit int) ([]Track, error) {
	return nil, engineUnavailable(SourceLyrics, "lyrics is not a searchable source; use Lyrics() instead")
}

// Lyrics fetches lyrics for a track: NetEase first when a numeric
// NetEase id is given (synced LRC), else LRCLib by title + artist.
// A NetEase "no lyrics" no longer blocks the LRCLib fallback
// (deep-audit Y2). Results are cached + singleflighted.
func (l *LyricsResolver) Lyrics(ctx context.Context, title, artist, neteaseID string) (*LyricsResult, error) {
	return l.LyricsWithDuration(ctx, title, artist, neteaseID, 0)
}

// LyricsWithDuration additionally uses duration for LRCLib
// confidence scoring when known.
func (l *LyricsResolver) LyricsWithDuration(ctx context.Context, title, artist, neteaseID string, durationSec int64) (*LyricsResult, error) {
	key := strings.Join(normWords(title), " ") + "|" +
		strings.Join(normWords(artist), " ") + "|" + strings.TrimSpace(neteaseID)
	l.mu.Lock()
	if l.cache == nil {
		l.cache = map[string]lyricsCacheEntry{}
		l.inflight = map[string]*lyricsCall{}
	}
	if e, ok := l.cache[key]; ok && time.Now().Before(e.expires) {
		l.mu.Unlock()
		return e.res, e.err
	}
	if call, ok := l.inflight[key]; ok {
		l.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &lyricsCall{done: make(chan struct{})}
	l.inflight[key] = call
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.inflight, key)
		if len(l.cache) >= lyricsCacheCap {
			// Evict expired first, then arbitrary oldest-ish.
			now := time.Now()
			for k, e := range l.cache {
				if now.After(e.expires) {
					delete(l.cache, k)
				}
			}
			for k := range l.cache {
				if len(l.cache) < lyricsCacheCap {
					break
				}
				delete(l.cache, k)
			}
		}
		ttl := lyricsPositiveTTL
		if call.err != nil {
			ttl = lyricsNegativeTTL
		}
		// Only cache misses, not transient source failures:
		// a 503 must not hide lyrics for an hour.
		if call.err == nil || isLyricsMiss(call.err) {
			l.cache[key] = lyricsCacheEntry{call.res, call.err, time.Now().Add(ttl)}
		}
		l.mu.Unlock()
		close(call.done)
	}()
	call.res, call.err = l.lyricsUncached(ctx, title, artist, neteaseID, durationSec)
	return call.res, call.err
}

func isLyricsMiss(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "has no lyrics for") ||
		strings.Contains(msg, "has no lyric text") ||
		strings.Contains(msg, "no confident LRCLib match")
}

func (l *LyricsResolver) lyricsUncached(ctx context.Context, title, artist, neteaseID string, durationSec int64) (*LyricsResult, error) {
	if neteaseID != "" && l.netease != nil {
		if id, err := strconv.ParseInt(strings.TrimSpace(neteaseID), 10, 64); err == nil {
			if res, err := l.neteaseLyrics(ctx, id, title, artist); err == nil {
				return res, nil
			}
			// Any NetEase failure (incl. explicit no-lyrics)
			// falls through to LRCLib.
		}
	}
	return l.lrclibLyrics(ctx, title, artist, durationSec)
}

// neteaseLyrics fetches synced LRC from NetEase.
func (l *LyricsResolver) neteaseLyrics(ctx context.Context, id int64, title, artist string) (*LyricsResult, error) {
	_ = ctx
	lyrics, err := l.netease.Lyrics(id)
	if err != nil {
		return nil, err
	}
	return &LyricsResult{
		Lyrics: lyrics, Source: "netease",
		TrackID: fmt.Sprint(id), Title: title, Artist: artist,
		Synced: strings.Contains(lyrics, "["),
	}, nil
}

// titleVariants yields lookup variants of a title: as-is, then
// with parenthetical/bracket suffixes, feat./ft. tails and
// remaster tags stripped (rustify variant loop, without its
// re-query-original bug).
var (
	lyricsParenRe  = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]\s*`)
	lyricsFeatRe   = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring)\s+.*$`)
	lyricsRemaster = regexp.MustCompile(`(?i)\s*[-–]\s*(remaster(ed)?|live|acoustic|radio edit).*$`)
)

func titleVariants(title string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" && !seen[strings.ToLower(v)] {
			seen[strings.ToLower(v)] = true
			out = append(out, v)
		}
	}
	add(title)
	v := lyricsParenRe.ReplaceAllString(title, " ")
	add(v)
	add(lyricsFeatRe.ReplaceAllString(v, ""))
	add(lyricsRemaster.ReplaceAllString(v, ""))
	add(strings.Split(title, " - ")[0])
	return out
}

// similarity is token-set Jaccard-ish coverage both ways.
func similarity(a, b string) float64 {
	ta, tb := tokenSet(a), tokenSet(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	hit := 0
	for w := range ta {
		if tb[w] {
			hit++
		}
	}
	return float64(hit) / float64(max(len(ta), len(tb)))
}

type lrclibHit struct {
	TrackName    string  `json:"trackName"`
	Name         string  `json:"name"`
	ArtistName   string  `json:"artistName"`
	PlainLyrics  string  `json:"plainLyrics"`
	SyncedLyrics string  `json:"syncedLyrics"`
	Instrumental bool    `json:"instrumental"`
	Duration     float64 `json:"duration"`
}

// pickLRCLibHit chooses the confident hit: title AND artist
// similarity >= lyricsConfidence (artist waived when unknown),
// duration within 10s preferred, synced preferred. Nil = no
// confident match (never first-hit-accept, deep-audit Y1).
func pickLRCLibHit(data []lrclibHit, title, artist string, durationSec int64) *lrclibHit {
	var best *lrclibHit
	bestScore := -1.0
	for i := range data {
		d := &data[i]
		name := d.TrackName
		if name == "" {
			name = d.Name
		}
		titleSim := similarity(title, name)
		// Variant titles (stripped) may match better.
		for _, v := range titleVariants(title) {
			if s := similarity(v, name); s > titleSim {
				titleSim = s
			}
		}
		if titleSim < lyricsConfidence {
			continue
		}
		artistSim := 1.0
		if strings.TrimSpace(artist) != "" {
			artistSim = similarity(strings.Split(artist, ",")[0], d.ArtistName)
			if artistSim < lyricsConfidence {
				continue
			}
		}
		if d.PlainLyrics == "" && d.SyncedLyrics == "" && !d.Instrumental {
			continue
		}
		score := titleSim + artistSim
		if d.SyncedLyrics != "" {
			score += 0.1
		}
		if durationSec > 0 && d.Duration > 0 {
			diff := d.Duration - float64(durationSec)
			if diff < 0 {
				diff = -diff
			}
			if diff <= 3 {
				score += 0.2
			} else if diff > 15 {
				score -= 0.3
			}
		}
		if score > bestScore {
			best, bestScore = d, score
		}
	}
	return best
}

// lrclibLyrics fetches lyrics from LRCLib trying title variants,
// scoring every hit for confidence. One retry on transient
// (5xx/transport) failure only — a 4xx is not retried.
func (l *LyricsResolver) lrclibLyrics(ctx context.Context, title, artist string, durationSec int64) (*LyricsResult, error) {
	firstArtist := strings.TrimSpace(strings.Split(artist, ",")[0])
	if strings.TrimSpace(title) == "" && firstArtist == "" {
		return nil, engineUnavailable(SourceLyrics, "no title/artist to look lyrics up for")
	}
	base := l.lrclibBase
	if base == "" {
		base = "https://lrclib.net"
	}
	var lastErr error
	sawResults := false
	for _, variant := range titleVariants(title) {
		q := strings.TrimSpace(strings.Join([]string{variant, firstArtist}, " "))
		if q == "" {
			continue
		}
		endpoint := base + "/api/search?" + url.Values{"q": {q}}.Encode()
		for attempt := 0; attempt < 2; attempt++ {
			var data []lrclibHit
			if err := getJSON(ctx, endpoint, nil, &data); err != nil {
				lastErr = err
				if attempt == 0 && isTransientHTTP(err) {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(500 * time.Millisecond):
					}
					continue
				}
				break
			}
			if len(data) > 0 {
				sawResults = true
			}
			hit := pickLRCLibHit(data, title, artist, durationSec)
			if hit == nil {
				break // try next variant
			}
			lyrics := hit.SyncedLyrics
			synced := true
			if lyrics == "" {
				lyrics = hit.PlainLyrics
				synced = false
			}
			if lyrics == "" && !hit.Instrumental {
				break
			}
			name := hit.TrackName
			if name == "" {
				name = hit.Name
			}
			return &LyricsResult{
				Lyrics: lyrics, Source: "lrclib",
				Title: name, Artist: hit.ArtistName,
				Synced: synced, Instrumental: hit.Instrumental,
			}, nil
		}
	}
	if lastErr != nil && !sawResults {
		return nil, fmt.Errorf("lyrics: LRCLib request failed: %v", lastErr)
	}
	if sawResults {
		return nil, fmt.Errorf("lyrics: no confident LRCLib match for %q by %q", title, artist)
	}
	return nil, fmt.Errorf("lyrics: LRCLib has no lyrics for %q", strings.TrimSpace(title+" "+firstArtist))
}

func isTransientHTTP(err error) bool {
	msg := err.Error()
	for _, code := range []string{"HTTP 429", "HTTP 500", "HTTP 502", "HTTP 503", "HTTP 504"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return !strings.Contains(msg, "HTTP 4")
}

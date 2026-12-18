package resolver

// Cross-source match scoring (TODO1-B, deep-audit S1): the
// ladder used to rank by source preference alone, each source
// returning its top-1 — a wrong live/remix/cover from the
// preferred source beat the exact recording elsewhere. Now
// every candidate (ladder results and within-source search
// hits) is scored against the query: title/artist token
// overlap, version-marker penalties (live/remix/cover/... only
// when the query did not ask for them), duration sanity, and
// preview demotion. Soulseek's scorer was the in-tree model.

import (
	"math"
	"strings"
)

var versionMarkers = []string{
	"live", "remix", "cover", "karaoke", "instrumental",
	"nightcore", "sped", "slowed", "reverb", "8d", "mashup",
	"jukebox", "compilation", "tribute", "rendition",
	"acoustic", "unplugged", "demo", "rehearsal",
}

func tokenSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range normWords(s) {
		out[w] = true
	}
	return out
}

// tokenOverlap is |a∩b| / |a| (query coverage), 0 when a empty.
func tokenOverlap(a, b map[string]bool) float64 {
	if len(a) == 0 {
		return 0
	}
	hit := 0
	for w := range a {
		if b[w] {
			hit++
		}
	}
	return float64(hit) / float64(len(a))
}

// ScoreTrack scores track as a match for a free-text query in
// [0,1]. Exported for merged-search ranking (search/query.go).
func ScoreTrack(query string, t Track) float64 {
	q := tokenSet(query)
	if len(q) == 0 {
		return 0
	}
	title := tokenSet(t.Title)
	artist := tokenSet(t.Artist)
	both := map[string]bool{}
	for w := range title {
		both[w] = true
	}
	for w := range artist {
		both[w] = true
	}
	score := 0.65*tokenOverlap(q, both) + 0.35*tokenOverlap(q, title)
	// Exact normalized title is the strongest single signal.
	if strings.Join(normWords(t.Title), " ") == strings.Join(normWords(query), " ") {
		score = math.Max(score, 0.95)
	}
	// Version markers the query did not ask for penalize.
	for _, m := range versionMarkers {
		if title[m] && !q[m] {
			score -= 0.18
		}
	}
	// Duration sanity: interludes/jingles and hour-long mixes
	// are rarely the named song.
	if t.DurationSec > 0 {
		if t.DurationSec < 45 {
			score -= 0.15
		}
		if t.DurationSec > 900 {
			score -= 0.15
		}
	}
	if t.IsLive && !q["live"] {
		score -= 0.2
	}
	if IsPreviewURL(t.StreamURL) {
		score -= 0.3
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return score
}

// bestHit picks the highest-scored hit; ties keep upstream
// order (the source's own ranking). A hit must beat the top-1
// by a margin to displace it, so upstream relevance still
// counts when scores are close.
func bestHit(query string, hits []Track) (Track, bool) {
	if len(hits) == 0 {
		return Track{}, false
	}
	best := hits[0]
	bestScore := ScoreTrack(query, best)
	for _, h := range hits[1:] {
		if s := ScoreTrack(query, h); s > bestScore+0.08 {
			best, bestScore = h, s
		}
	}
	return best, true
}

// rankHits orders hits by score desc, stable for ties.
func rankHits(query string, hits []Track) []Track {
	type scored struct {
		t     Track
		score float64
		idx   int
	}
	ss := make([]scored, len(hits))
	for i, h := range hits {
		ss[i] = scored{h, ScoreTrack(query, h), i}
	}
	for i := 1; i < len(ss); i++ {
		for j := i; j > 0 && (ss[j].score > ss[j-1].score ||
			(ss[j].score == ss[j-1].score && ss[j].idx < ss[j-1].idx)); j-- {
			ss[j], ss[j-1] = ss[j-1], ss[j]
		}
	}
	out := make([]Track, len(ss))
	for i, s := range ss {
		out[i] = s.t
	}
	return out
}

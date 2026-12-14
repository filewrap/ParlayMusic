// Autoplay picker: taste/history/artist/lang-mood search candidates.
// No YouTube Mix/RD source (removed 2026-12-14, user order).
package handlers

import (
	"context"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/room"
)


// fetchAutoplayCandidates collects up to want ready candidates
// for req across the tier chain. A nil error with fewer than
// want (including zero) means the tiers ran and the filters
// left that many; a non-nil error means every tier fetch failed.
func fetchAutoplayCandidates(ctx context.Context, reg *resolver.Registry, req room.PickRequest, want int, source string) ([]model.Track, error) {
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
		if source == "youtube" {
			q := track.URL
			if q == "" { q = track.Artist + " " + track.Title }
			yt, err := reg.ResolveYouTubeYuki(ctx, q)
			if err != nil { return false }
			if yt.Title == q || yt.Artist == "" { yt.Title, yt.Artist, yt.DurationSec, yt.DurationStr, yt.Thumbnail = track.Title, track.Artist, track.DurationSec, track.DurationStr, track.Thumbnail }
			return add(yt)
		}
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
	addSearch := func(query string) {
		if query == "" || len(pool) >= poolCap {
			return
		}
		var results []model.Track; var err error
		if source == "youtube" {
			results, err = reg.Search(ctx, resolver.SourceYouTube, query, 8)
		} else if source == "jiosaavn" {
			results, err = reg.Search(ctx, resolver.SourceJioSaavn, query, 8)
		} else {
			results, err = searchLadder(ctx, reg, query, 8)
		}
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
	// Taste/history candidates: recent artists (frequency), last artist,
	// recent titles. No YouTube Mix/RD source.
	for _, q := range tasteQueries(req) {
		addSearch(q)
		if len(pool) >= poolCap { break }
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

func tasteQueries(req room.PickRequest) []string {
 counts:=map[string]int{}; var artists []string
 addArtist:=func(a string){a=strings.TrimSpace(a); if a==""||a=="Unknown"{return}; if counts[a]==0{artists=append(artists,a)}; counts[a]++}
 for _,t:=range req.Recent{addArtist(t.Artist)}
 addArtist(req.Last.Artist)
 // frequency desc, stable-ish
 for i:=0;i<len(artists);i++{for j:=i+1;j<len(artists);j++{if counts[artists[j]]>counts[artists[i]]{artists[i],artists[j]=artists[j],artists[i]}}}
 var qs []string; seenQ:=map[string]bool{}
 addQ:=func(q string){q=strings.TrimSpace(q); if q!=""&&!seenQ[q]{seenQ[q]=true;qs=append(qs,q)}}
 if req.Last.Artist!=""&&req.Last.Artist!="Unknown"{addQ(req.Last.Artist+" songs")}
 for _,a:=range artists{addQ(a+" songs"); if len(qs)>=4{break}}
 if t:=cleanTitleForSimilar(req.Last.Title);t!=""{addQ(t+" similar songs")}
 // recent title taste (last 3 distinct)
 n:=0; for i:=len(req.Recent)-1;i>=0&&n<3;i--{if t:=cleanTitleForSimilar(req.Recent[i].Title);t!=""{addQ(t+" similar songs");n++}}
 if q:=langMoodQuery(req.Lang,req.Mood);q!=""{addQ(q)}
 return qs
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

// searchLadder searches JioSaavn/Deezer only (NetEase dropped: poor picks).
func searchLadder(ctx context.Context, reg *resolver.Registry, query string, limit int) ([]model.Track, error) {
 var out []model.Track; var lastErr error; anyOK:=false
 for _,src:=range []resolver.Source{resolver.SourceJioSaavn,resolver.SourceDeezer}{
  results,err:=reg.Search(ctx,src,query,limit)
  if err!=nil{lastErr=err;continue}
  anyOK=true; softShuffle(results); out=append(out,results...)
 }
 if !anyOK{return nil,lastErr}
 return out,nil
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


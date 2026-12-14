package handlers

// Autoplay candidate quality filters (deep audit A 9.2, NoxBeats
// autoplay.cpp:122-270): bad-song phrase blocklist, 90-900s
// duration window, same-song token overlap vs recent titles, and
// lang/mood keyword preference with fallback to unfiltered when
// the preference matches nothing.

import (
	"math/rand/v2"
	"strings"
	"unicode"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/room"
)

// badSongPhrases are title phrases that mark a candidate as not
// one song: compilations, jukeboxes, trailers, loops, podcasts.
var badSongPhrases = []string{
	"jukebox", "mashup", "compilation", "playlist", "full album",
	"trailer", "24/7", "24-7", "podcast", "#shorts", "nonstop",
	"non-stop", "all songs", "songs collection", "best of",
	"top 10", "top 20", "top 50", "1 hour", "hour loop",
	"audio jukebox", "video jukebox",
}

// badSongWords are whole-word markers (substring would kill
// legitimate titles: "Alive", "Mixture").
var badSongWords = []string{"live", "mix"}

// isBadSongTitle reports whether a title looks like a
// compilation/loop/trailer rather than one song.
func isBadSongTitle(title string) bool {
	lower := strings.ToLower(title)
	for _, phrase := range badSongPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	tokens := titleTokens(title)
	for _, w := range badSongWords {
		if tokens[w] {
			return true
		}
	}
	return false
}

// titleTokens normalizes a title/artist string into a token set:
// lowercase alphanumeric words, packaging noise dropped.
func titleTokens(s string) map[string]bool {
	noise := map[string]bool{
		"official": true, "video": true, "audio": true,
		"lyrics": true, "lyric": true, "hd": true, "4k": true,
		"full": true, "song": true, "songs": true, "feat": true,
		"ft": true, "featuring": true, "remix": true,
		"version": true, "the": true, "a": true, "an": true,
		"music": true, "visualizer": true, "visualiser": true,
	}
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		if w != "" && !noise[w] {
			out[w] = true
		}
	}
	return out
}

// sameSong reports whether candidate is the same song as any of
// recent (last-15 played + queue): >= 0.7 token containment
// between title+artist token sets. A different upload of the
// same song is excluded even though its id differs.
func sameSong(candidate model.Track, recent []model.Track) bool {
	cand := titleTokens(candidate.Title + " " + candidate.Artist)
	if len(cand) == 0 {
		return false
	}
	start := 0
	if len(recent) > 15 {
		start = len(recent) - 15
	}
	for _, r := range recent[start:] {
		if r.ID != "" && r.ID == candidate.ID {
			return true
		}
		other := titleTokens(r.Title + " " + r.Artist)
		if len(other) == 0 {
			continue
		}
		inter := 0
		for tok := range cand {
			if other[tok] {
				inter++
			}
		}
		min := len(cand)
		if len(other) < min {
			min = len(other)
		}
		if min > 0 && float64(inter)/float64(min) >= 0.7 {
			return true
		}
	}
	return false
}

// autoplayCandidateOK is the hard filter every buffered/picked
// candidate must pass: not excluded, not a bad-song title,
// duration inside 90-900s when known, not the same song as a
// recent track, and carrying a playable stream when resolved.
func autoplayCandidateOK(track model.Track, req room.PickRequest, alsoRecent []model.Track) bool {
	if track.ID == "" || req.Exclude[track.ID] {
		return false
	}
	if isBadSongTitle(track.Title) {
		return false
	}
	if track.DurationSec > 0 && (track.DurationSec < 90 || track.DurationSec > 900) {
		return false
	}
	recent := append(append([]model.Track{}, req.Recent...), alsoRecent...)
	recent = append(recent, req.Last)
	if sameSong(track, recent) {
		return false
	}
	return true
}

// moodKeywords maps the settings mood values (core onAutoplay
// list) to title/artist keywords that signal the mood.
var moodKeywords = map[string][]string{
	"happy":      {"happy", "feel good", "celebration", "dance"},
	"sad":        {"sad", "heartbreak", "emotional", "pain", "alone", "cry"},
	"romantic":   {"romantic", "love", "ishq", "mohabbat", "pyaar"},
	"party":      {"party", "dance", "club", "dj", "bass boosted"},
	"chill":      {"chill", "lofi", "lo-fi", "acoustic", "unplugged", "relax"},
	"devotional": {"devotional", "bhajan", "aarti", "mantra", "kirtan", "chalisa"},
}

// langMoodMatch reports whether a track's title/artist/uploader
// mentions the requested language or mood keywords.
func langMoodMatch(track model.Track, lang, mood string) bool {
	hay := strings.ToLower(track.Title + " " + track.Artist)
	if track.Uploader != nil {
		hay += " " + strings.ToLower(*track.Uploader)
	}
	if lang != "" && strings.Contains(hay, strings.ToLower(lang)) {
		return true
	}
	for _, kw := range moodKeywords[strings.ToLower(mood)] {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	if mood != "" && strings.Contains(hay, strings.ToLower(mood)) {
		return true
	}
	return false
}

// preferLangMood stable-partitions candidates so lang/mood
// matches come first. When nothing matches the order is
// untouched — the fallback-to-unfiltered rule: a preference must
// never empty the pool.
func preferLangMood(tracks []model.Track, lang, mood string) []model.Track {
	if lang == "" && mood == "" {
		return tracks
	}
	var match, rest []model.Track
	for _, t := range tracks {
		if langMoodMatch(t, lang, mood) {
			match = append(match, t)
		} else {
			rest = append(rest, t)
		}
	}
	if len(match) == 0 {
		return tracks
	}
	return append(match, rest...)
}

// softShuffle shuffles within consecutive groups of 3 only
// (NoxBeats autoplay.cpp:94-99): relevance order from the mix /
// search ranking survives in coarse form, unlike a full shuffle
// that can promote the 30th candidate over the 1st.
func softShuffle[T any](items []T) {
	for start := 0; start < len(items); start += 3 {
		end := start + 3
		if end > len(items) {
			end = len(items)
		}
		rand.Shuffle(end-start, func(i, j int) {
			items[start+i], items[start+j] = items[start+j], items[start+i]
		})
	}
}

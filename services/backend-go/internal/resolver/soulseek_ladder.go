package resolver

// Soulseek query ladder + folder phase + lossy gate + PM chat
// (TODO1 group C; deepE E3/E4/E5/E6/E30, source: music-bot
// soulseek/matcher.py, selection.py, client.py, flows/
// soulseek_chat.py). The scorer was already ported; this is the
// policy around it that was not:
//
//   - Query ladder: cleaned primary -> title-only -> ASCII-fold ->
//     junk-token rescue, early exit once the top candidate
//     satisfies (match >= 45 or blend >= 70), preseed pool scored
//     before any network search, failed (peer,file) exclude set,
//     diagnostics that distinguish only-lossy / no-match / nothing.
//   - Zero-burst throttle probe: 3 consecutive empty searches are
//     suspected silent server drops — 90 s cooldown, re-run once,
//     then trust empties for 300 s. The search lock is held across
//     pacing + search so concurrent searches cannot both pass.
//   - Folder phase for albums: one peer folder covering >= 75% of
//     the tracklist is downloaded whole (joint pair assignment),
//     K=2 consecutive failures abandons the folder peer for the
//     next chain alternative, gap-fill respects the folder's modal
//     quality lock, the album pool preseeds gap-fill, and the
//     failed-keys set is shared across phases.
//   - Lossy gate: mp3 >= 256 kbps / m4a only, and only when the
//     caller opted in (accept_lossy). A lossless miss with an
//     acceptable lossy copy present reports LossyAvailableError
//     with a preview summary instead of a blanket failure.
//   - PM chat: slskd conversations read/send for the /chat
//     forwarding surface (download package owns opt-in state).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// --- lossy gate (selection.py is_acceptable_lossy) -------------------

const soulseekMP3MinKbps = 256

// isAcceptableLossy is the lossy-fallback gate: mp3 at >= 256 kbps
// or m4a (which may be ALAC — indistinguishable without parsing).
// ogg/opus/wav/aiff never qualify, whatever their bitrate.
func isAcceptableLossy(f slskdFile) bool {
	switch f.Extension() {
	case "mp3":
		return f.BitRate >= soulseekMP3MinKbps
	case "m4a":
		return true
	}
	return false
}

// LossyAvailableError reports a lossless miss where an acceptable
// lossy copy exists (music-bot downloader.py lossy preview). The
// caller surfaces Summary as the opt-in prompt; re-issuing with
// accept_lossy=true downloads it. It is NOT an engine failure —
// the search ran.
type LossyAvailableError struct {
	Summary string // e.g. "mp3 320 kbps"
	Query   string
}

func (e *LossyAvailableError) Error() string {
	return fmt.Sprintf("Soulseek search for %q found nothing usable lossless; lossy fallback available (%s)", e.Query, e.Summary)
}

// SoulseekOptions carries the per-download policy knobs.
type SoulseekOptions struct {
	// AcceptLossy opts into the lossy gate (mp3>=256/m4a) after a
	// lossless miss. False = lossless only + LossyAvailableError.
	AcceptLossy bool
	// Exclude holds "username\x00filename" keys that already failed
	// a transfer; they are dropped before scoring.
	Exclude map[string]bool
}

func soulseekKey(username, filename string) string {
	return username + "\x00" + strings.ToLower(filename)
}

// --- query ladder (matcher.py) ---------------------------------------

var soulseekParensVersionRe = regexp.MustCompile(
	`(?i)\s*[\(\[](?:explicit|clean|deluxe|remaster(?:ed)?|expanded|anniversary|special|bonus[^)\]]*|.*\bversion\b[^)\]]*)[\)\]]`)
var soulseekPunctRe = regexp.MustCompile(`[\\/:*?"<>|\[\]()]+`)
var soulseekSpaceRe = regexp.MustCompile(`\s+`)

// cleanSoulseekQuery strips noise that would not help a Soulseek
// text search. Diacritics are kept — slskd's index is
// accent-sensitive, so they are load-bearing.
func cleanSoulseekQuery(text string) string {
	text = soulseekParensVersionRe.ReplaceAllString(text, "")
	text = soulseekPunctRe.ReplaceAllString(text, " ")
	return strings.TrimSpace(soulseekSpaceRe.ReplaceAllString(text, " "))
}

// latinFold maps common precomposed Latin letters to their ASCII
// base (the NFKD + strip-combining-marks fold, without x/text).
var latinFold = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae",
	'ç': "c", 'è': "e", 'é': "e", 'ê': "e", 'ë': "e",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'ñ': "n", 'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o", 'œ': "oe",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'ÿ': "y", 'ß': "ss",
	'ā': "a", 'ă': "a", 'ą': "a", 'ć': "c", 'ĉ': "c", 'ċ': "c", 'č': "c",
	'ď': "d", 'đ': "d", 'ē': "e", 'ĕ': "e", 'ė': "e", 'ę': "e", 'ě': "e",
	'ĝ': "g", 'ğ': "g", 'ġ': "g", 'ģ': "g", 'ĥ': "h", 'ħ': "h",
	'ĩ': "i", 'ī': "i", 'ĭ': "i", 'į': "i", 'ı': "i", 'ĵ': "j", 'ķ': "k",
	'ĺ': "l", 'ļ': "l", 'ľ': "l", 'ŀ': "l", 'ł': "l",
	'ń': "n", 'ņ': "n", 'ň': "n", 'ŋ': "n",
	'ō': "o", 'ŏ': "o", 'ő': "o", 'ŕ': "r", 'ŗ': "r", 'ř': "r",
	'ś': "s", 'ŝ': "s", 'ş': "s", 'š': "s", 'ţ': "t", 'ť': "t", 'ŧ': "t",
	'ũ': "u", 'ū': "u", 'ŭ': "u", 'ů': "u", 'ű': "u", 'ų': "u",
	'ŵ': "w", 'ŷ': "y", 'ź': "z", 'ż': "z", 'ž': "z", 'þ': "th", 'ð': "d",
	'ș': "s", 'ț': "t", 'ə': "e",
}

// asciiFold strips diacritics for peers who name files without
// them. Combining marks are dropped; precomposed letters fold via
// latinFold; anything else non-ASCII is kept (Cyrillic/CJK names
// are real metadata, not noise).
func asciiFold(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if rep, ok := latinFold[unicode.ToLower(r)]; ok {
			if unicode.IsUpper(r) && rep != "" {
				b.WriteString(strings.ToUpper(rep[:1]) + rep[1:])
			} else {
				b.WriteString(rep)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func hasDiacritics(s string) bool { return asciiFold(s) != s }

// junkRatio is the share of symbol-soup / unexpected-script runes
// (matcher.py _junk_ratio): > 0.2 means peers almost certainly did
// not index the title under this spelling.
func junkRatio(s string) float64 {
	if s == "" {
		return 0
	}
	bad, total := 0, 0
	for _, r := range s {
		total++
		if unicode.IsSpace(r) || r == '\'' || r == '-' {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if r < 0x250 || // Latin + extensions
				(r >= 0x370 && r < 0x400) || // Greek
				(r >= 0x400 && r < 0x500) || // Cyrillic
				(r >= 0x590 && r < 0x900) || // Hebrew/Arabic/Devanagari
				(r >= 0x3040 && r < 0xD800) || // CJK/kana/hangul
				(r >= 0xAC00 && r < 0xD800) {
				continue
			}
			bad++
			continue
		}
		bad++
	}
	return float64(bad) / float64(total)
}

var soulseekTokenRescueRe = regexp.MustCompile(`[A-Za-z0-9]{3,}`)

func tokenRescue(s string) string {
	return strings.Join(soulseekTokenRescueRe.FindAllString(s, -1), " ")
}

// buildSoulseekQueries returns the ladder for one track/album:
// primary first, then the fallbacks that target specific failure
// modes (title-only for OST/compilation artist mismatch,
// ASCII-fold for diacritic-less peer names, junk-token rescue).
func buildSoulseekQueries(artist, title string) []string {
	a := cleanSoulseekQuery(artist)
	t := cleanSoulseekQuery(title)
	var primary string
	switch {
	case a != "" && t != "":
		primary = a + " " + t
	case t != "":
		primary = t
	case a != "":
		primary = a
	default:
		return nil
	}
	var fallbacks []string
	if a != "" && t != "" && !strings.EqualFold(a, t) {
		fallbacks = append(fallbacks, t)
	}
	if hasDiacritics(primary) {
		fallbacks = append(fallbacks, asciiFold(primary))
		if a != "" && t != "" {
			fallbacks = append(fallbacks, asciiFold(t))
		}
	}
	if t != "" && junkRatio(t) > 0.2 {
		if rescued := tokenRescue(t); a != "" && rescued != "" {
			fallbacks = append(fallbacks, a+" "+rescued)
		}
		if a != "" {
			fallbacks = append(fallbacks, a)
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, q := range append([]string{primary}, fallbacks...) {
		k := strings.ToLower(q)
		if q == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, q)
	}
	return out
}

// searchSatisfied is the ladder early-exit (selection.py): identity
// this confident does not need another paced search.
func searchSatisfied(c scoredTrack) bool {
	return c.MatchScore >= soulseekSearchSatisfiedMatch ||
		c.Score >= soulseekSearchSatisfiedBlend
}

// soulseekDiag collects what the ladder actually surfaced so an
// empty result is reported honestly (matcher.py diag).
type soulseekDiag struct {
	FilesSeen      int
	UsableSeen     int
	LossyDropped   int
	BestLossyLabel string
	bestLossyKbps  int
}

func (d *soulseekDiag) noteLossy(f slskdFile) {
	if !isAcceptableLossy(f) {
		return
	}
	d.LossyDropped++
	if f.Extension() == "mp3" {
		if f.BitRate >= d.bestLossyKbps {
			d.bestLossyKbps = f.BitRate
			if f.BitRate > 0 {
				d.BestLossyLabel = fmt.Sprintf("mp3 %d kbps", f.BitRate)
			} else {
				d.BestLossyLabel = "mp3"
			}
		}
	} else if d.BestLossyLabel == "" {
		d.BestLossyLabel = f.Extension()
	}
}

// emptyReason renders the honest empty-result diagnosis.
func (d *soulseekDiag) emptyReason(query string) error {
	if d.BestLossyLabel != "" {
		return &LossyAvailableError{Summary: d.BestLossyLabel, Query: query}
	}
	if d.FilesSeen > 0 {
		return engineUnavailable(SourceSoulseek,
			"Soulseek search for %q found nothing usable (%d files seen, none matched)", query, d.FilesSeen)
	}
	return engineUnavailable(SourceSoulseek,
		"Soulseek search for %q found nothing usable", query)
}

// searchLadder runs the query ladder for one track and returns
// scored candidates (best first). preseed files are scored before
// any network search (album pool reuse); a satisfied preseed pick
// costs zero searches. acceptLossy admits the lossy gate instead
// of FLAC-only.
func (s *SoulseekResolver) searchLadder(ctx context.Context, artist, title string, durationSec int, acceptLossy bool, exclude map[string]bool, preseed []slskdFile) ([]scoredTrack, *soulseekDiag, error) {
	diag := &soulseekDiag{}
	queries := buildSoulseekQueries(artist, title)
	if len(queries) == 0 {
		return nil, diag, engineUnavailable(SourceSoulseek, "Soulseek search: empty artist/title")
	}
	seen := map[string]bool{}
	var pooled []slskdFile
	absorb := func(files []slskdFile) {
		for _, f := range files {
			diag.FilesSeen++
			usable := f.IsLossless() || (acceptLossy && isAcceptableLossy(f))
			if !usable {
				if !f.IsLossless() {
					diag.noteLossy(f)
				}
				continue
			}
			key := soulseekKey(f.Username, f.Filename)
			if exclude[key] || seen[key] {
				continue
			}
			seen[key] = true
			pooled = append(pooled, f)
			diag.UsableSeen++
		}
	}
	scored := func() []scoredTrack {
		return scoreTrackResults(pooled, artist, title, durationSec)
	}
	if len(preseed) > 0 {
		absorb(preseed)
		if c := scored(); len(c) > 0 && searchSatisfied(c[0]) {
			return c, diag, nil
		}
	}
	for i, q := range queries {
		responses, err := s.search(ctx, q, 18, 180)
		if err != nil {
			if len(pooled) == 0 && i == 0 {
				return nil, diag, err
			}
			break // score whatever we have; do not hammer a struggling server
		}
		absorb(flattenResponses(responses, false))
		if c := scored(); len(c) > 0 && searchSatisfied(c[0]) {
			return c, diag, nil
		}
		if len(pooled) >= 60 {
			break // diminishing returns (matcher.py)
		}
	}
	return scored(), diag, nil
}

// --- zero-burst throttle probe (client.py search) --------------------

// searchPaced is the raw serialized search (renamed body in
// soulseek.go: searchOnce). search wraps it with the zero-burst
// probe: 3 consecutive empty searches => suspected silent server
// drop, cool down 90 s, re-run once, then trust empties 300 s.
func (s *SoulseekResolver) search(ctx context.Context, query string, timeoutSecs, responseLimit int) ([]slskdSearchResponse, error) {
	return s.searchProbe(ctx, query, timeoutSecs, responseLimit, false)
}

func (s *SoulseekResolver) searchProbe(ctx context.Context, query string, timeoutSecs, responseLimit int, isProbe bool) ([]slskdSearchResponse, error) {
	responses, err := s.searchOnce(ctx, query, timeoutSecs, responseLimit)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if len(responses) > 0 {
		s.zeroStreak = 0
		s.mu.Unlock()
		return responses, nil
	}
	s.zeroStreak++
	streak := s.zeroStreak
	trusted := time.Now().Before(s.zeroVerifiedUntil)
	s.mu.Unlock()
	if isProbe || streak < slskdZeroBurstThreshold || trusted {
		return responses, nil
	}
	// Suspected throttling: defer the next search start by the
	// cooldown, then re-run this query once.
	s.mu.Lock()
	cooldownUntil := time.Now().Add(time.Duration(slskdZeroCooldownSecs * float64(time.Second)))
	if cooldownUntil.After(s.nextSearchAt) {
		s.nextSearchAt = cooldownUntil
	}
	s.mu.Unlock()
	retry, err := s.searchProbe(ctx, query, timeoutSecs, responseLimit, true)
	if err != nil {
		return nil, err
	}
	if len(retry) == 0 {
		s.mu.Lock()
		s.zeroVerifiedUntil = time.Now().Add(300 * time.Second)
		s.zeroStreak = 0
		s.mu.Unlock()
	}
	return retry, nil
}

// --- folder phase (scorer.py score_folder_results + selection.py) ----

const (
	soulseekFolderCoverageMin = 0.75
	soulseekPeerAbandonK      = 2
	soulseekMaxPeerAttempts   = 3
)

type peerFolder struct {
	Username    string
	Directory   string
	Files       []slskdFile
	HasFreeSlot bool
	UploadSpeed int64
	QueueLength int
}

type scoredFolder struct {
	Folder       peerFolder
	Score        float64
	MatchedFiles []*slskdFile // parallel to tracklist, nil = missing
	MissingCount int
}

func groupByFolder(files []slskdFile) []peerFolder {
	byKey := map[string]*peerFolder{}
	var order []string
	for _, f := range files {
		k := f.Username + "\x00" + f.Directory()
		folder, ok := byKey[k]
		if !ok {
			folder = &peerFolder{Username: f.Username, Directory: f.Directory(),
				HasFreeSlot: f.HasFreeSlot, UploadSpeed: f.UploadSpeed, QueueLength: f.QueueLength}
			byKey[k] = folder
			order = append(order, k)
		}
		folder.Files = append(folder.Files, f)
	}
	out := make([]peerFolder, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

var leadingNumberRe = regexp.MustCompile(`^\s*(\d{1,3})\b`)

func leadingNumber(basename string) int {
	m := leadingNumberRe.FindStringSubmatch(basename)
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// matchFolderToTracks assigns folder files to the tracklist by
// joint pair score (duration closeness + title overlap + leading
// track-number hint), globally best pairs first. The result is
// parallel to the tracklist — nil where no file matched.
func matchFolderToTracks(folder peerFolder, durations []int, titles []string) ([]*slskdFile, int) {
	var available []slskdFile
	for _, f := range folder.Files {
		if f.IsLossless() {
			available = append(available, f)
		}
	}
	if len(available) == 0 {
		available = folder.Files
	}
	type pair struct {
		score float64
		diff  int
		track int
		file  int
	}
	var pairs []pair
	for i, want := range durations {
		titleWords := wordSet(titles[i])
		for j, f := range available {
			if f.LengthSeconds <= 0 || want <= 0 {
				continue
			}
			diff := f.LengthSeconds - want
			if diff < 0 {
				diff = -diff
			}
			if diff > 5 {
				continue
			}
			titleRatio := 0.0
			if len(titleWords) > 0 {
				fnWords := wordSet(f.Basename())
				hit := 0
				for w := range titleWords {
					if fnWords[w] {
						hit++
					}
				}
				titleRatio = float64(hit) / float64(len(titleWords))
			}
			hint := 0.0
			if leadingNumber(f.Basename()) == i+1 {
				hint = 1.0
			}
			pairs = append(pairs, pair{score: -float64(diff) + 3.0*titleRatio + hint,
				diff: diff, track: i, file: j})
		}
	}
	sort.Slice(pairs, func(a, b int) bool {
		if pairs[a].score != pairs[b].score {
			return pairs[a].score > pairs[b].score
		}
		if pairs[a].diff != pairs[b].diff {
			return pairs[a].diff < pairs[b].diff
		}
		if pairs[a].track != pairs[b].track {
			return pairs[a].track < pairs[b].track
		}
		return pairs[a].file < pairs[b].file
	})
	matched := make([]*slskdFile, len(durations))
	used := map[int]bool{}
	for _, p := range pairs {
		if matched[p.track] != nil || used[p.file] {
			continue
		}
		f := available[p.file]
		matched[p.track] = &f
		used[p.file] = true
	}
	missing := 0
	for _, m := range matched {
		if m == nil {
			missing++
		}
	}
	return matched, missing
}

// scoreFolderResults ranks peer folders as album-bundle candidates
// (scorer.py): coverage + quality + reliability + filename
// relevance, heavy missing penalty, worst version penalty, quality
// cap on the whole folder.
func scoreFolderResults(folders []peerFolder, durations []int, titles []string, albumArtist, albumTitle string) []scoredFolder {
	n := len(durations)
	if n == 0 {
		return nil
	}
	var out []scoredFolder
	for _, folder := range folders {
		var basenames []string
		for _, f := range folder.Files {
			basenames = append(basenames, f.Basename())
		}
		if !artistInPath(folder.Directory, strings.Join(basenames, " "), albumArtist) {
			continue
		}
		matched, missing := matchFolderToTracks(folder, durations, titles)
		var concrete []*slskdFile
		for _, m := range matched {
			if m != nil {
				concrete = append(concrete, m)
			}
		}
		if len(concrete) == 0 {
			continue
		}
		overCap := false
		for _, f := range concrete {
			if exceedsCap(f.BitDepth, f.SampleRate) {
				overCap = true
				break
			}
		}
		if overCap {
			continue
		}
		coverage := float64(len(concrete)) / float64(n) * 50.0
		bdSum, srSum, relSum := 0.0, 0.0, 0.0
		for _, f := range concrete {
			bd, sr := f.BitDepth, f.SampleRate
			if bd == 0 {
				bd = 16
			}
			if sr == 0 {
				sr = 44100
			}
			bdSum += float64(bd)
			srSum += float64(sr)
			relSum += filenameRelevance(strings.ToLower(f.Basename()), albumArtist, albumTitle)
		}
		quality := qualityScore(int(bdSum/float64(len(concrete))), int(srSum/float64(len(concrete))))
		reliability := reliabilityScore(folder.HasFreeSlot, folder.UploadSpeed, folder.QueueLength)
		fnameRel := relSum / float64(len(concrete))
		missingPenalty := 1.0 - float64(missing)/float64(n)*2.0
		if missingPenalty < 0.05 {
			missingPenalty = 0.05
		}
		worstVersion := 1.0
		for i, f := range matched {
			if f == nil {
				continue
			}
			t := albumTitle
			if i < len(titles) && titles[i] != "" {
				t = titles[i]
			}
			if p := versionPenalty(strings.ToLower(f.Basename()), strings.ToLower(t)); p < worstVersion {
				worstVersion = p
			}
		}
		score := (coverage + quality + reliability + fnameRel) * missingPenalty * worstVersion
		out = append(out, scoredFolder{Folder: folder, Score: score,
			MatchedFiles: matched, MissingCount: missing})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// modalQuality is the folder's dominant (bitDepth, sampleRate) —
// the quality lock gap-fill respects (selection.py).
func modalQuality(matched []*slskdFile) (int, int) {
	counts := map[[2]int]int{}
	var best [2]int
	bestN := 0
	for _, f := range matched {
		if f == nil || (f.BitDepth == 0 && f.SampleRate == 0) {
			continue
		}
		k := [2]int{f.BitDepth, f.SampleRate}
		counts[k]++
		if counts[k] > bestN {
			bestN = counts[k]
			best = k
		}
	}
	return best[0], best[1]
}

// orderQualityLocked promotes the first candidate matching the
// (bitDepth, sampleRate) lock; no match keeps the ranked order
// (a mismatched track beats a missing one).
func orderQualityLocked(candidates []scoredTrack, lockBD, lockSR int) []scoredTrack {
	if (lockBD == 0 && lockSR == 0) || len(candidates) == 0 {
		return candidates
	}
	for i, c := range candidates {
		for _, src := range c.Sources {
			if (lockBD == 0 || src.BitDepth == lockBD) &&
				(lockSR == 0 || src.SampleRate == lockSR) {
				if i == 0 {
					return candidates
				}
				out := []scoredTrack{c}
				out = append(out, candidates[:i]...)
				out = append(out, candidates[i+1:]...)
				return out
			}
		}
	}
	return candidates
}

// findAlbumFolders runs the album query ladder, unioning folder
// sightings across queries, stopping at the first complete folder.
// Returns ranked folders + the lossless pool for gap-fill preseed.
func (s *SoulseekResolver) findAlbumFolders(ctx context.Context, artist, album string, durations []int, titles []string) ([]scoredFolder, []slskdFile, error) {
	queries := buildSoulseekQueries(artist, album)
	if len(queries) == 0 {
		return nil, nil, nil
	}
	folders := map[string]*peerFolder{}
	var order []string
	var scored []scoredFolder
	for qi, q := range queries {
		responses, err := s.search(ctx, q, 20, 200)
		if err != nil {
			if len(folders) == 0 && qi == 0 {
				return nil, nil, err
			}
			break
		}
		for _, folder := range groupByFolder(flattenResponses(responses, true)) {
			k := folder.Username + "\x00" + folder.Directory
			if known, ok := folders[k]; ok {
				seen := map[string]bool{}
				for _, f := range known.Files {
					seen[strings.ToLower(f.Filename)] = true
				}
				for _, f := range folder.Files {
					if !seen[strings.ToLower(f.Filename)] {
						known.Files = append(known.Files, f)
					}
				}
				known.HasFreeSlot = folder.HasFreeSlot
				known.UploadSpeed = folder.UploadSpeed
				known.QueueLength = folder.QueueLength
			} else {
				f := folder
				folders[k] = &f
				order = append(order, k)
			}
		}
		var all []peerFolder
		for _, k := range order {
			all = append(all, *folders[k])
		}
		scored = scoreFolderResults(all, durations, titles, artist, album)
		if len(scored) > 0 && scored[0].MissingCount == 0 {
			break
		}
	}
	var pool []slskdFile
	for _, k := range order {
		pool = append(pool, folders[k].Files...)
	}
	return scored, pool, nil
}

// AlbumTrackResult is one album track's outcome.
type AlbumTrackResult struct {
	Track  Track
	Path   string
	Peer   string
	Format string
	Err    error
}

// DownloadAlbum downloads an album via the folder phase with
// per-track gap-fill (downloader.py download_album policy):
// coverage >= 0.75 folder chain, K=2 consecutive failures abandons
// a folder peer, modal quality lock for gap-fill, album pool
// preseeds gap-fill, failed (peer,file) keys shared across phases.
// onTrack (optional) reports per-track state for the checklist.
func (s *SoulseekResolver) DownloadAlbum(ctx context.Context, artist, album string, tracks []Track, destDir string, opts SoulseekOptions, onProgress ProgressFunc, onTrack func(title, state string, peer, reason *string)) ([]AlbumTrackResult, error) {
	if !s.slskdAvailable(ctx) {
		return nil, &EngineUnavailable{Source: SourceSoulseek,
			Why: fmt.Sprintf("slskd unreachable at %s", s.slskdBaseURL())}
	}
	durations := make([]int, len(tracks))
	titles := make([]string, len(tracks))
	for i, t := range tracks {
		durations[i] = int(t.DurationSec)
		titles[i] = t.Title
	}
	results := make([]AlbumTrackResult, len(tracks))
	for i, t := range tracks {
		results[i].Track = t
	}
	failedKeys := map[string]bool{}
	for k := range opts.Exclude {
		failedKeys[k] = true
	}
	remaining := map[int]bool{}
	for i := range tracks {
		remaining[i] = true
	}
	report := func(i int, state string, peer, reason *string) {
		if onTrack != nil {
			title := tracks[i].Title
			if tracks[i].Artist != "" {
				title = tracks[i].Artist + " - " + tracks[i].Title
			}
			onTrack(title, state, peer, reason)
		}
	}
	tryFile := func(i int, f slskdFile) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		report(i, "downloading", &f.Username, nil)
		path, err := s.transferOne(ctx, f, destDir, onProgress, true)
		if err != nil {
			failedKeys[soulseekKey(f.Username, f.Filename)] = true
			return err
		}
		results[i].Path = path
		results[i].Peer = f.Username
		results[i].Format = strings.ToUpper(f.Extension())
		delete(remaining, i)
		report(i, "done", &f.Username, nil)
		return nil
	}

	folders, pool, err := s.findAlbumFolders(ctx, artist, album, durations, titles)
	if err != nil {
		return nil, err
	}
	lockBD, lockSR := 0, 0
	if len(folders) > 0 {
		coverage := float64(len(tracks)-folders[0].MissingCount) / float64(len(tracks))
		if coverage >= soulseekFolderCoverageMin {
			lockBD, lockSR = modalQuality(folders[0].MatchedFiles)
			// Walk the folder chain; K consecutive failures from
			// one peer abandons it for the next alternative.
			for _, folder := range folders {
				if len(remaining) == 0 {
					break
				}
				consecutiveFails := 0
				for i, f := range folder.MatchedFiles {
					if f == nil || !remaining[i] {
						continue
					}
					if failedKeys[soulseekKey(f.Username, f.Filename)] {
						continue
					}
					if err := tryFile(i, *f); err != nil {
						if ctx.Err() != nil {
							return results, ctx.Err()
						}
						consecutiveFails++
						if consecutiveFails >= soulseekPeerAbandonK {
							break
						}
					} else {
						consecutiveFails = 0
					}
				}
			}
		}
	}
	// Gap-fill: per-track ladder preseeded from the album pool,
	// quality-locked ordering, shared exclude set.
	for i := range tracks {
		if !remaining[i] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return results, err
		}
		trackArtist := tracks[i].Artist
		if trackArtist == "" {
			trackArtist = artist
		}
		candidates, diag, serr := s.searchLadder(ctx, trackArtist, tracks[i].Title,
			int(tracks[i].DurationSec), opts.AcceptLossy, failedKeys, pool)
		if serr != nil {
			results[i].Err = serr
			reason := serr.Error()
			report(i, "failed", nil, &reason)
			continue
		}
		if len(candidates) == 0 {
			// Lossless miss with lossy present: one honest retry
			// is the caller's opt-in; here report the diag.
			results[i].Err = diag.emptyReason(trackArtist + " " + tracks[i].Title)
			reason := results[i].Err.Error()
			report(i, "failed", nil, &reason)
			continue
		}
		candidates = orderQualityLocked(candidates, lockBD, lockSR)
		var lastErr error
		attempts := 0
	outer:
		for _, cand := range candidates {
			for _, src := range cand.Sources {
				if attempts >= soulseekMaxPeerAttempts {
					break outer
				}
				attempts++
				if err := tryFile(i, src); err == nil {
					lastErr = nil
					break outer
				} else {
					lastErr = err
					if ctx.Err() != nil {
						return results, ctx.Err()
					}
				}
			}
		}
		if remaining[i] {
			if lastErr == nil {
				lastErr = fmt.Errorf("no peer returned a usable file")
			}
			results[i].Err = lastErr
			reason := lastErr.Error()
			report(i, "failed", nil, &reason)
		}
	}
	return results, nil
}

// transferOne enqueues one file and waits for it, returning the
// located path. Slow-peer abandonment is honoured when allowed.
func (s *SoulseekResolver) transferOne(ctx context.Context, f slskdFile, destDir string, onProgress ProgressFunc, allowSlowSwitch bool) (string, error) {
	runID := NewRunID()
	if err := s.enqueue(ctx, f.Username, []slskdFile{{Filename: f.Filename, Size: f.Size}}); err != nil {
		// Attach-to-existing: a duplicate enqueue after a restart
		// means the transfer is already live — wait on it instead
		// of failing the candidate (downloader.py idempotent
		// enqueue). Only when slskd already tracks this file.
		if rows, rerr := s.getDownloads(ctx, f.Username); rerr == nil {
			found := false
			for _, row := range rows {
				if fname, _ := row["filename"].(string); fname == f.Filename {
					found = true
					break
				}
			}
			if !found {
				return "", err
			}
		} else {
			return "", err
		}
	}
	state, err := s.waitForFile(ctx, f.Username, f.Filename, runID, onProgress, allowSlowSwitch)
	if err != nil {
		return "", err
	}
	if !strings.Contains(strings.ToLower(state), "succeeded") {
		return "", fmt.Errorf("transfer ended in state %q", state)
	}
	return s.locateDownloaded(ctx, f.Username, f.Filename, destDir)
}

// --- PM chat (flows/soulseek_chat.py + providers.py) -----------------

// SoulseekMessage is one slskd private message.
type SoulseekMessage struct {
	ID        string `json:"id"`
	Direction string `json:"direction"` // incoming | outgoing
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
}

// SoulseekConversation is one peer's PM thread.
type SoulseekConversation struct {
	Username string            `json:"username"`
	Messages []SoulseekMessage `json:"messages"`
}

// SoulseekConfigured reports whether slskd answers (chat surface
// gate: unconfigured/down is an honest refusal, not a silent no-op).
func (s *SoulseekResolver) SoulseekConfigured(ctx context.Context) bool {
	return s.slskdAvailable(ctx)
}

// Conversations reads all slskd PM conversations. slskd splits
// this into GET /conversations (usernames) + GET
// /conversations/{username} (messages); both are read here.
func (s *SoulseekResolver) Conversations(ctx context.Context) ([]SoulseekConversation, error) {
	raw, _, err := s.slskdRequest(ctx, http.MethodGet, "/conversations", nil)
	if err != nil {
		return nil, err
	}
	// Shape A: full conversations with messages inline.
	var full []SoulseekConversation
	if json.Unmarshal(raw, &full) == nil && len(full) > 0 && len(full[0].Messages) > 0 {
		return full, nil
	}
	// Shape B: list of {username, ...} summaries.
	var summaries []struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(raw, &summaries); err != nil {
		return nil, fmt.Errorf("slskd conversations: %w", err)
	}
	out := make([]SoulseekConversation, 0, len(summaries))
	for _, sum := range summaries {
		if sum.Username == "" {
			continue
		}
		rawConv, _, err := s.slskdRequest(ctx, http.MethodGet,
			"/conversations/"+url.PathEscape(sum.Username), nil)
		if err != nil {
			continue
		}
		var conv SoulseekConversation
		if json.Unmarshal(rawConv, &conv) == nil {
			if conv.Username == "" {
				conv.Username = sum.Username
			}
			out = append(out, conv)
			continue
		}
		var msgs []SoulseekMessage
		if json.Unmarshal(rawConv, &msgs) == nil {
			out = append(out, SoulseekConversation{Username: sum.Username, Messages: msgs})
		}
	}
	return out, nil
}

// SendPrivateMessage sends one PM to a Soulseek peer via slskd.
func (s *SoulseekResolver) SendPrivateMessage(ctx context.Context, username, text string) error {
	if strings.TrimSpace(username) == "" || strings.TrimSpace(text) == "" {
		return fmt.Errorf("soulseek PM: username and text are required")
	}
	_, _, err := s.slskdRequest(ctx, http.MethodPost,
		"/conversations/"+url.PathEscape(username),
		map[string]any{"message": text})
	return err
}

// soulseekChatPollSecs is the PM poll interval (config.py
// SLSKD_CHAT_POLL_SECS, default 15, floor 5).
func SoulseekChatPollSecs() int {
	if v := strings.TrimSpace(os.Getenv("SLSKD_CHAT_POLL_SECS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 5 {
			return n
		}
	}
	return 15
}

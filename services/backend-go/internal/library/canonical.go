package library

// Canonical metadata for maintain/retag proposals (TODO1 group C;
// deepE E19, source: music-bot maintenance.py + retagger.py +
// metadata/deezer.py + metadata/lastfm.py + metadata/api.py
// lrclib exact-get).
//
// Before this, proposeTagsRetag echoed the index title/artist/
// album back — genre/year/track/lyrics/comment were never
// proposed, so maintain/retag could not repair them. Now the
// proposal source is Deezer canonical metadata (album genres,
// release year, track position/total, canonical title/artist/
// album), merged with Last.fm community genre tags when
// LASTFM_API_KEY is set (noise-filtered, Title-Cased), plus
// LRCLIB exact-get lyrics (track+artist+album+duration,
// instrumental excluded). Cover embedding stays out: Tags has no
// cover field and the native writers preserve existing artwork
// frames/blocks untouched.
//
// Every fetch is best-effort: no match / network failure falls
// back to the index/path proposal, never blocks the preview.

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
	"sync"
	"time"
)

// canonicalMeta is the Deezer/Last.fm/LRCLIB proposal for one file.
type canonicalMeta struct {
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	Genre       string
	Track       string // "3/12"
	Year        string
	Lyrics      string
	Comment     string // Deezer anchor, fill-only
	AlbumID     int64
}

// canonicalCache memoises album lookups per preview build so a
// 12-track album costs one Deezer album fetch, not twelve.
type canonicalCache struct {
	mu     sync.Mutex
	albums map[string]*deezerAlbumMeta
}

type deezerAlbumMeta struct {
	ID          int64
	Title       string
	Artist      string
	Genres      []string
	ReleaseDate string
	NbTracks    int
	Tracks      []deezerTrackMeta
}

type deezerTrackMeta struct {
	Title         string
	Artist        string
	TrackPosition int
	Duration      int
}

var (
	// deezerAPIBase / lrclibAPIBase / lastfmAPIBase are vars so
	// tests can point them at httptest servers.
	deezerAPIBase = "https://api.deezer.com"
	lrclibAPIBase = "https://lrclib.net"
	lastfmAPIBase = "https://ws.audioscrobbler.com/2.0/"
)

func canonicalHTTPGet(ctx context.Context, rawURL string, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// cleanDeezerQuery strips the decorations Deezer search chokes on
// (metadata/deezer.py): [Explicit], (Deluxe), trailing year,
// feat./& co-artists.
var (
	deezerExplicitRe = regexp.MustCompile(`(?i)\s*[\(\[](explicit|clean|deluxe|expanded|anniversary)[\)\]]`)
	deezerYearRe     = regexp.MustCompile(`\s*[\(\[]?(?:19|20)\d{2}[\)\]]?\s*$`)
	deezerFeatRe     = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring)\s+.*$`)
)

func cleanDeezerQuery(s string) string {
	s = deezerExplicitRe.ReplaceAllString(s, "")
	s = deezerFeatRe.ReplaceAllString(s, "")
	s = deezerYearRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// wordOverlapOK requires a >=3-char word in common (deezer.py
// match verification — first-hit without it retags the wrong
// artist's same-title album).
func wordOverlapOK(a, b string) bool {
	words := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(a)) {
		if len(w) >= 3 {
			words[w] = true
		}
	}
	for _, w := range strings.Fields(strings.ToLower(b)) {
		if len(w) >= 3 && words[w] {
			return true
		}
	}
	return false
}

// fetchDeezerAlbum resolves artist+album to canonical album
// metadata: advanced search -> plain -> title-only, limit 5,
// exact-artist preferred, word-overlap verified.
func fetchDeezerAlbum(ctx context.Context, artist, album string) (*deezerAlbumMeta, error) {
	artist = cleanDeezerQuery(artist)
	album = cleanDeezerQuery(album)
	if album == "" {
		return nil, fmt.Errorf("no album to look up")
	}
	queries := []string{}
	if artist != "" {
		queries = append(queries,
			fmt.Sprintf(`artist:"%s" album:"%s"`, artist, album),
			artist+" "+album)
	}
	queries = append(queries, album)
	var albumID int64
	for _, q := range queries {
		var data struct {
			Data []struct {
				ID     int64  `json:"id"`
				Title  string `json:"title"`
				Artist struct {
					Name string `json:"name"`
				} `json:"artist"`
			} `json:"data"`
		}
		u := deezerAPIBase + "/search/album?q=" + url.QueryEscape(q) + "&limit=5"
		if err := canonicalHTTPGet(ctx, u, nil, &data); err != nil {
			continue
		}
		var fallback int64
		for _, item := range data.Data {
			if !wordOverlapOK(item.Title, album) {
				continue
			}
			if artist == "" || strings.EqualFold(item.Artist.Name, artist) {
				albumID = item.ID
				break
			}
			if fallback == 0 && wordOverlapOK(item.Artist.Name, artist) {
				fallback = item.ID
			}
		}
		if albumID == 0 {
			albumID = fallback
		}
		if albumID != 0 {
			break
		}
	}
	if albumID == 0 {
		return nil, fmt.Errorf("no Deezer album match for %q - %q", artist, album)
	}
	var alb struct {
		ID          int64  `json:"id"`
		Title       string `json:"title"`
		ReleaseDate string `json:"release_date"`
		NbTracks    int    `json:"nb_tracks"`
		Artist      struct {
			Name string `json:"name"`
		} `json:"artist"`
		Genres struct {
			Data []struct {
				Name string `json:"name"`
			} `json:"data"`
		} `json:"genres"`
		Tracks struct {
			Data []struct {
				Title         string `json:"title"`
				Duration      int    `json:"duration"`
				TrackPosition int    `json:"track_position"`
				Artist        struct {
					Name string `json:"name"`
				} `json:"artist"`
			} `json:"data"`
		} `json:"tracks"`
	}
	if err := canonicalHTTPGet(ctx, fmt.Sprintf("%s/album/%d", deezerAPIBase, albumID), nil, &alb); err != nil {
		return nil, err
	}
	meta := &deezerAlbumMeta{
		ID: alb.ID, Title: alb.Title, Artist: alb.Artist.Name,
		ReleaseDate: alb.ReleaseDate, NbTracks: alb.NbTracks,
	}
	for _, g := range alb.Genres.Data {
		if g.Name != "" {
			meta.Genres = append(meta.Genres, g.Name)
		}
	}
	for _, t := range alb.Tracks.Data {
		meta.Tracks = append(meta.Tracks, deezerTrackMeta{
			Title: t.Title, Artist: t.Artist.Name,
			TrackPosition: t.TrackPosition, Duration: t.Duration,
		})
	}
	if meta.NbTracks == 0 {
		meta.NbTracks = len(meta.Tracks)
	}
	return meta, nil
}

// --- Last.fm genre tags (metadata/lastfm.py) -------------------------

var lastfmNoiseTags = map[string]bool{
	"seen live": true, "love": true, "loved": true, "loves": true,
	"love it": true, "loved it": true, "5 stars": true, "5 star": true,
	"10/10": true, "perfect": true, "amazing": true, "awesome": true,
	"good": true, "great": true, "the best": true, "best": true,
	"best of": true, "all time": true, "all time favorites": true,
	"all time favourites": true, "peak": true, "fire": true, "ai": true,
	"goat": true, "goated": true, "banger": true, "bangers": true,
	"slay": true, "all": true, "no genre": true, "untagged": true,
	"(no genre)": true, "misc": true, "spotify": true, "youtube": true,
	"deezer": true, "tidal": true, "soundcloud": true, "bandcamp": true,
	"soulseek": true, "qobuz": true, "applemusic": true,
	"apple music": true, "amazon music": true, "music": true,
	"song": true, "songs": true, "track": true, "tracks": true,
	"album": true, "albums": true, "playlist": true, "playlists": true,
	"saved": true, "library": true, "discography": true,
	"want to hear": true, "going to hear": true, "to listen": true,
	"to hear": true, "to check out": true, "need to hear": true,
	"want": true, "wishlist": true,
}

var (
	lastfmYearRe      = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	lastfmBestOfRe    = regexp.MustCompile(`(?i)^best\s+`)
	lastfmFavouriteRe = regexp.MustCompile(`(?i)^favou?rite[s]?\b`)
	lastfmDecadeRe    = regexp.MustCompile(`(\d)([A-Z])\b`)
)

func lastfmIsNoise(tag, artist, album string) bool {
	t := strings.ToLower(strings.TrimSpace(tag))
	if len(t) < 2 || lastfmNoiseTags[t] {
		return true
	}
	if lastfmYearRe.MatchString(t) || lastfmBestOfRe.MatchString(t) ||
		lastfmFavouriteRe.MatchString(t) {
		return true
	}
	// Keymash spam: <3 unique letters in a 4+ char tag.
	if len(t) >= 4 {
		unique := map[rune]bool{}
		for _, r := range t {
			if r >= 'a' && r <= 'z' {
				unique[r] = true
			}
		}
		if len(unique) < 3 {
			return true
		}
	}
	return (artist != "" && t == strings.ToLower(artist)) ||
		(album != "" && t == strings.ToLower(album))
}

func normalizeGenreTag(tag string) string {
	words := strings.Fields(strings.TrimSpace(tag))
	for i, w := range words {
		lower := strings.ToLower(w)
		words[i] = strings.ToUpper(lower[:1]) + lower[1:]
	}
	return lastfmDecadeRe.ReplaceAllString(strings.Join(words, " "), "$1"+strings.ToLower("$2"))
}

// fetchLastfmGenres returns filtered top community tags for an
// album, or nil on any failure / missing key (best-effort).
func fetchLastfmGenres(ctx context.Context, artist, album string) []string {
	key := strings.TrimSpace(os.Getenv("LASTFM_API_KEY"))
	if key == "" || artist == "" || album == "" {
		return nil
	}
	params := url.Values{
		"method": {"album.getTopTags"}, "artist": {artist},
		"album": {album}, "api_key": {key}, "format": {"json"},
		"autocorrect": {"1"},
	}
	var data struct {
		TopTags struct {
			Tag json.RawMessage `json:"tag"`
		} `json:"toptags"`
		Error int `json:"error"`
	}
	headers := map[string]string{"User-Agent": "parlay (music library retag)"}
	if err := canonicalHTTPGet(ctx, lastfmAPIBase+"?"+params.Encode(), headers, &data); err != nil {
		return nil
	}
	if data.Error != 0 {
		return nil
	}
	type tagEntry struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	var tags []tagEntry
	if json.Unmarshal(data.TopTags.Tag, &tags) != nil {
		var single tagEntry
		if json.Unmarshal(data.TopTags.Tag, &single) != nil {
			return nil
		}
		tags = []tagEntry{single}
	}
	var candidates []tagEntry
	for _, t := range tags {
		if t.Count < 5 || lastfmIsNoise(t.Name, artist, album) {
			continue
		}
		candidates = append(candidates, t)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Count > candidates[j].Count })
	seen := map[string]bool{}
	var out []string
	for _, t := range candidates {
		normalized := normalizeGenreTag(t.Name)
		k := strings.ToLower(normalized)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, normalized)
		if len(out) >= 5 {
			break
		}
	}
	return out
}

// fetchLRCLIBLyrics is the exact-get lyrics lookup (metadata/
// api.py): track+artist+album+duration, instrumental excluded.
func fetchLRCLIBLyrics(ctx context.Context, title, artist, album string, durationSec int) string {
	if title == "" || artist == "" {
		return ""
	}
	params := url.Values{
		"track_name": {title}, "artist_name": {artist},
	}
	if album != "" {
		params.Set("album_name", album)
	}
	if durationSec > 0 {
		params.Set("duration", strconv.Itoa(durationSec))
	}
	var data struct {
		PlainLyrics  string `json:"plainLyrics"`
		SyncedLyrics string `json:"syncedLyrics"`
		Instrumental bool   `json:"instrumental"`
	}
	if err := canonicalHTTPGet(ctx, lrclibAPIBase+"/api/get?"+params.Encode(), nil, &data); err != nil {
		return ""
	}
	if data.Instrumental {
		return ""
	}
	if data.SyncedLyrics != "" {
		return data.SyncedLyrics
	}
	return data.PlainLyrics
}

// canonicalFor builds the canonical proposal for one library
// track. Album metadata is cached per artist+album across the
// preview; lyrics are fetched per track only when wantLyrics.
func (c *canonicalCache) canonicalFor(ctx context.Context, t browseTrack, wantLyrics bool) *canonicalMeta {
	artist := t.Artist
	album := t.Album
	if album == "" {
		return nil
	}
	key := strings.ToLower(artist + "\x00" + album)
	c.mu.Lock()
	if c.albums == nil {
		c.albums = map[string]*deezerAlbumMeta{}
	}
	meta, cached := c.albums[key]
	c.mu.Unlock()
	if !cached {
		fetched, err := fetchDeezerAlbum(ctx, artist, album)
		if err == nil {
			// Merge Last.fm fine-grained genres into Deezer's.
			for _, g := range fetchLastfmGenres(ctx, fetched.Artist, fetched.Title) {
				dup := false
				for _, existing := range fetched.Genres {
					if strings.EqualFold(existing, g) {
						dup = true
						break
					}
				}
				if !dup {
					fetched.Genres = append(fetched.Genres, g)
				}
			}
			meta = fetched
		}
		c.mu.Lock()
		c.albums[key] = meta // nil caches the miss too
		c.mu.Unlock()
	}
	if meta == nil {
		return nil
	}
	out := &canonicalMeta{
		Album: meta.Title, AlbumArtist: meta.Artist, AlbumID: meta.ID,
		Genre:   strings.Join(meta.Genres, "; "),
		Comment: fmt.Sprintf("deezer:album:%d", meta.ID),
	}
	if len(meta.ReleaseDate) >= 4 {
		out.Year = meta.ReleaseDate[:4]
	}
	// Match the file to its canonical track by normalised title.
	wantTitle := strings.ToLower(cleanDeezerQuery(t.Title))
	for _, track := range meta.Tracks {
		if strings.ToLower(cleanDeezerQuery(track.Title)) == wantTitle ||
			wordOverlapOK(track.Title, t.Title) && strings.EqualFold(cleanDeezerQuery(track.Title), cleanDeezerQuery(t.Title)) {
			out.Title = track.Title
			out.Artist = track.Artist
			if out.Artist == "" {
				out.Artist = meta.Artist
			}
			if track.TrackPosition > 0 {
				out.Track = strconv.Itoa(track.TrackPosition)
				if meta.NbTracks > 0 {
					out.Track += "/" + strconv.Itoa(meta.NbTracks)
				}
			}
			if wantLyrics {
				out.Lyrics = fetchLRCLIBLyrics(ctx, track.Title, out.Artist, meta.Title, track.Duration)
			}
			break
		}
	}
	if out.Title == "" {
		// Album matched but the track did not: album-level fields
		// (genre/year/album) are still canonical; title/artist/
		// track stay unproposed rather than guessed.
		out.Artist = ""
	}
	return out
}

// applyCanonical overlays canonical fields onto a proposal.
// replace=true (retag): canonical wins. replace=false
// (maintain fill): only gaps are filled. Comment is always
// fill-only — an existing peer-curated credit is never wiped.
func applyCanonical(proposed Tags, current Tags, meta *canonicalMeta, replace bool) Tags {
	if meta == nil {
		return proposed
	}
	set := func(field, value string) {
		if value == "" {
			return
		}
		if replace || proposed.get(field) == "" {
			proposed.set(field, value)
		}
	}
	set("title", meta.Title)
	set("artist", meta.Artist)
	set("album_artist", meta.AlbumArtist)
	set("album", meta.Album)
	set("genre", meta.Genre)
	set("track", meta.Track)
	set("year", meta.Year)
	set("lyrics", meta.Lyrics)
	if current.Comment == "" && proposed.Comment == "" {
		proposed.Comment = meta.Comment
	}
	return proposed
}

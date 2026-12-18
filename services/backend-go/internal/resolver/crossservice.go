package resolver

// Cross-service link resolver (port group B item 15; source:
// eeegoloauq/music-bot src/metadata/resolver.py:1-287, which
// supersedes lemonic song.link / rustify song_link.rs).
//
// Resolve any music URL to a canonical (kind, Deezer id) pair plus
// the title/artist it was matched from. Strategy, in order — first
// that succeeds wins (resolver.py resolve_link):
//
//  1. Direct Deezer URL        -> parse the id, zero network
//  2. Shazam                    -> Apple Music URL preprocess
//     (song/<id> maps straight; track/<id> via the Shazam
//     discovery API's applemusicplay action)
//  3. Tidal URL                 -> scrape og:title -> Deezer search
//  4. Spotify URL               -> embed page __NEXT_DATA__ JSON
//     -> Deezer search (open.spotify.com serves og: tags only to
//     non-browser UAs; the embed page ships the entity as JSON
//     whatever the UA — resolver.py _resolve_spotify)
//  5. Apple Music URL           -> iTunes Lookup API -> Deezer
//     search (also the NoxBeats links.cpp Apple shape, item 10)
//  6. YouTube / YT Music video  -> oEmbed title -> Deezer search
//     (Topic channels carry the bare title; music videos put
//     "Artist - Song (Official Video)" in the title; the junk
//     bracket strip is resolver.py _YT_TITLE_JUNK_RE)
//
// Anything else returns an honest engine_unavailable error; the
// caller suggests searching by name. No third-party API key is
// involved anywhere (the TgMusicBot api.go shape needed one —
// not ported).

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Canonical is one cross-service resolution: the Deezer kind/id the
// link maps to, plus the metadata the match was made from (empty
// for a direct Deezer link, which needs no network).
type Canonical struct {
	Kind     string `json:"kind"` // "track" | "album"
	DeezerID string `json:"deezer_id"`
	Title    string `json:"title,omitempty"`
	Artist   string `json:"artist,omitempty"`
	Source   string `json:"source"` // deezer|shazam|tidal|spotify|apple|youtube
	URL      string `json:"url"`
}

// DeezerURL renders the canonical Deezer link for c.
func (c Canonical) DeezerURL() string {
	return "https://www.deezer.com/" + c.Kind + "/" + c.DeezerID
}

var (
	csDeezerAlbumRe = regexp.MustCompile(`(?i)deezer\.com/(?:[a-z]{2}/)?album/(\d+)`)
	csDeezerTrackRe = regexp.MustCompile(`(?i)deezer\.com/(?:[a-z]{2}/)?track/(\d+)`)
	csTidalRe       = regexp.MustCompile(`(?i)(?:listen\.)?tidal\.com/(?:browse/)?(album|track)/(\d+)`)
	csSpotifyRe     = regexp.MustCompile(`(?i)open\.spotify\.com/(?:intl-[a-z]{2}/)?(album|track)/([A-Za-z0-9]+)`)
	csAppleRe       = regexp.MustCompile(`(?i)music\.apple\.com/[a-z]{2}/album/[^/]+/(\d+)(?:\?i=(\d+))?`)
	csAppleSongRe   = regexp.MustCompile(`(?i)music\.apple\.com/[a-z]{2}/song/(?:[^/?]+/)?(\d+)`)
	csYouTubeRe     = regexp.MustCompile(`(?i)(?:youtube\.com/watch\?(?:\S*?&)?v=|youtu\.be/)([\w-]{11})`)
	csShazamSongRe  = regexp.MustCompile(`(?i)shazam\.com/(?:[a-z]{2}(?:-[a-z]{2})?/)?song/(\d+)`)
	csShazamTrackRe = regexp.MustCompile(`(?i)shazam\.com/(?:[a-z]{2}(?:-[a-z]{2})?/)?track/(\d+)`)
	// "(Official Music Video)", "[4K Remaster]", "(Lyrics)" and kin.
	csYTJunkRe   = regexp.MustCompile(`(?i)\s*[\(\[][^\)\]]*\b(?:official|video|audio|lyrics?|visuali[sz]er|remaster(?:ed)?|hd|4k|mv)\b[^\)\]]*[\)\]]`)
	csNextDataRe = regexp.MustCompile(`(?s)<script id="__NEXT_DATA__" type="application/json">(.*?)</script>`)
	csCamelRe    = regexp.MustCompile(`([a-z])([A-Z])`)
)

const csBrowserUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

// linkResolver carries the injectable endpoints (tests point them
// at httptest servers; production uses the real hosts).
type linkResolver struct {
	http            *http.Client
	deezerAPI       string // https://api.deezer.com
	itunesAPI       string // https://itunes.apple.com
	spotifyEmbed    string // https://open.spotify.com/embed
	youtubeOEmbed   string
	shazamDiscovery string
	tidalBase       string // "" = use the link's own host
}

func newLinkResolver() *linkResolver {
	return &linkResolver{
		http:            &http.Client{Timeout: 15 * time.Second},
		deezerAPI:       "https://api.deezer.com",
		itunesAPI:       "https://itunes.apple.com",
		spotifyEmbed:    "https://open.spotify.com/embed",
		youtubeOEmbed:   "https://www.youtube.com/oembed",
		shazamDiscovery: "https://www.shazam.com/discovery/v5/en-US/US/web/-/track",
	}
}

// ResolveLink resolves a cross-service music link to its canonical
// Deezer (kind, id). See the package comment for the strategy order.
func ResolveLink(ctx context.Context, rawURL string) (Canonical, error) {
	return newLinkResolver().resolve(ctx, rawURL)
}

// DeezerFind searches Deezer for artist+title (kind track|album)
// and returns the first id — the upload identify ladder's
// artist+album rung (music-bot upload_import.py).
func DeezerFind(ctx context.Context, kind, artist, title string) (string, bool) {
	return newLinkResolver().deezerFind(ctx, kind, artist, title)
}

func (l *linkResolver) resolve(ctx context.Context, rawURL string) (Canonical, error) {
	u := strings.TrimSpace(rawURL)
	// 1) direct Deezer — zero network.
	if m := csDeezerAlbumRe.FindStringSubmatch(u); m != nil {
		return Canonical{Kind: "album", DeezerID: m[1], Source: "deezer", URL: u}, nil
	}
	if m := csDeezerTrackRe.FindStringSubmatch(u); m != nil {
		return Canonical{Kind: "track", DeezerID: m[1], Source: "deezer", URL: u}, nil
	}
	// 2) Shazam -> Apple Music URL.
	source := ""
	if csShazamSongRe.MatchString(u) || csShazamTrackRe.MatchString(u) {
		source = "shazam"
		u = l.shazamToApple(ctx, u)
	}
	// 3..6) platform-direct resolvers.
	for _, step := range []struct {
		name string
		fn   func(context.Context, string) (Canonical, bool)
	}{
		{"tidal", l.resolveTidal},
		{"spotify", l.resolveSpotify},
		{"apple", l.resolveApple},
		{"youtube", l.resolveYouTube},
	} {
		if c, ok := step.fn(ctx, u); ok {
			if source == "" {
				source = step.name
			}
			c.Source = source
			c.URL = strings.TrimSpace(rawURL)
			return c, nil
		}
	}
	return Canonical{}, engineUnavailable("", "could not resolve %q to a canonical track/album; search by name instead", rawURL)
}

// shazamToApple maps a Shazam link to its Apple Music song URL
// (resolver.py _shazam_to_apple). On any failure the original URL
// is returned unchanged and the later steps simply do not match.
func (l *linkResolver) shazamToApple(ctx context.Context, u string) string {
	if m := csShazamSongRe.FindStringSubmatch(u); m != nil {
		return "https://music.apple.com/us/song/" + m[1]
	}
	m := csShazamTrackRe.FindStringSubmatch(u)
	if m == nil {
		return u
	}
	body, err := l.get(ctx, l.shazamDiscovery+"/"+m[1], 5*time.Second)
	if err != nil {
		return u
	}
	var data struct {
		Hub struct {
			Actions []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"actions"`
		} `json:"hub"`
	}
	if json.Unmarshal(body, &data) != nil {
		return u
	}
	for _, a := range data.Hub.Actions {
		if a.Type == "applemusicplay" && a.ID != "" {
			return "https://music.apple.com/us/song/" + a.ID
		}
	}
	return u
}

// ogMeta returns the content of <meta property="og:<prop>" ...>,
// either attribute order (NoxBeats links.cpp meta() + resolver.py
// _og_meta; Tidal/Apple pages emit both orders in the wild).
func ogMeta(page, prop string) string {
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`(?i)<meta\s+[^>]*property=["']og:` + prop + `["'][^>]*content=["']([^"']+)["']`),
		regexp.MustCompile(`(?i)<meta\s+[^>]*content=["']([^"']+)["'][^>]*property=["']og:` + prop + `["']`),
	} {
		if m := re.FindStringSubmatch(page); m != nil {
			return html.UnescapeString(strings.TrimSpace(m[1]))
		}
	}
	return ""
}

// resolveTidal scrapes the Tidal page og:title ("Artist - Title")
// and Deezer-searches it (resolver.py _resolve_tidal). Tidal
// sometimes refuses non-browser TLS fingerprints — a scrape
// failure falls through, never errors the whole resolve.
func (l *linkResolver) resolveTidal(ctx context.Context, u string) (Canonical, bool) {
	m := csTidalRe.FindStringSubmatch(u)
	if m == nil {
		return Canonical{}, false
	}
	kind := strings.ToLower(m[1])
	target := u
	if l.tidalBase != "" {
		target = l.tidalBase + "/" + kind + "/" + m[2]
	}
	artist, title, ok := l.tidalArtistTitle(ctx, target)
	if !ok {
		return Canonical{}, false
	}
	id, ok := l.deezerFind(ctx, kind, artist, title)
	if !ok {
		return Canonical{}, false
	}
	return Canonical{Kind: kind, DeezerID: id, Title: title, Artist: artist}, true
}

// tidalArtistTitle is the og:title half of the Tidal scrape, shared
// with the Tidal play lane (sources_extra.go TidalResolver).
func (l *linkResolver) tidalArtistTitle(ctx context.Context, pageURL string) (artist, title string, ok bool) {
	body, err := l.get(ctx, pageURL, 15*time.Second)
	if err != nil {
		return "", "", false
	}
	raw := ogMeta(string(body), "title")
	artist, title, found := strings.Cut(raw, " - ")
	if !found {
		return "", "", false
	}
	artist, title = strings.TrimSpace(artist), strings.TrimSpace(title)
	return artist, title, artist != "" && title != ""
}

func (l *linkResolver) resolveSpotify(ctx context.Context, u string) (Canonical, bool) {
	m := csSpotifyRe.FindStringSubmatch(u)
	if m == nil {
		return Canonical{}, false
	}
	kind, id := strings.ToLower(m[1]), m[2]
	body, err := l.get(ctx, l.spotifyEmbed+"/"+kind+"/"+id, 8*time.Second)
	if err != nil {
		return Canonical{}, false
	}
	artist, title := spotifyEmbedArtistTitle(string(body))
	if artist == "" || title == "" {
		return Canonical{}, false
	}
	dz, ok := l.deezerFind(ctx, kind, artist, title)
	if !ok {
		return Canonical{}, false
	}
	return Canonical{Kind: kind, DeezerID: dz, Title: title, Artist: artist}, true
}

// spotifyEmbedArtistTitle extracts (artist, title) from a Spotify
// embed page's __NEXT_DATA__ entity (resolver.py
// _spotify_embed_artist_title): tracks list artists, albums carry
// the artist in subtitle.
func spotifyEmbedArtistTitle(page string) (artist, title string) {
	m := csNextDataRe.FindStringSubmatch(page)
	if m == nil {
		return "", ""
	}
	var data struct {
		Props struct {
			PageProps struct {
				State struct {
					Data struct {
						Entity struct {
							Name     string `json:"name"`
							Title    string `json:"title"`
							Subtitle string `json:"subtitle"`
							Artists  []struct {
								Name string `json:"name"`
							} `json:"artists"`
						} `json:"entity"`
					} `json:"data"`
				} `json:"state"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if json.Unmarshal([]byte(m[1]), &data) != nil {
		return "", ""
	}
	e := data.Props.PageProps.State.Data.Entity
	title = strings.TrimSpace(e.Name)
	if title == "" {
		title = strings.TrimSpace(e.Title)
	}
	if len(e.Artists) > 0 {
		artist = strings.TrimSpace(e.Artists[0].Name)
	}
	if artist == "" {
		artist = strings.TrimSpace(e.Subtitle)
	}
	return artist, title
}

// itunesLookup is one iTunes Lookup API result row (the fields the
// Apple lane and the cross-service resolver read).
type itunesResult struct {
	WrapperType       string `json:"wrapperType"`
	Kind              string `json:"kind"`
	TrackName         string `json:"trackName"`
	ArtistName        string `json:"artistName"`
	CollectionName    string `json:"collectionName"`
	TrackTimeMillis   int64  `json:"trackTimeMillis"`
	ArtworkURL100     string `json:"artworkUrl100"`
	TrackViewURL      string `json:"trackViewUrl"`
	CollectionViewURL string `json:"collectionViewUrl"`
}

// appleIDs parses an Apple Music link into (albumID, trackID);
// either may be empty. Covers /album/<slug>/<id>?i=<track> and
// /song/(<slug>/)?<id> (resolver.py _APPLE_RE/_APPLE_SONG_RE,
// NoxBeats parse_apple_link).
func appleIDs(u string) (albumID, trackID string) {
	if m := csAppleRe.FindStringSubmatch(u); m != nil {
		return m[1], m[2]
	}
	if m := csAppleSongRe.FindStringSubmatch(u); m != nil {
		return "", m[1]
	}
	return "", ""
}

// itunesLookupByID calls the iTunes Lookup API (NoxBeats
// links.cpp: lookup?id=<id>&entity=song for albums, plain lookup
// for songs).
func (l *linkResolver) itunesLookupByID(ctx context.Context, id, entity string) ([]itunesResult, error) {
	q := url.Values{"id": {id}}
	if entity != "" {
		q.Set("entity", entity)
	}
	body, err := l.get(ctx, l.itunesAPI+"/lookup?"+q.Encode(), 8*time.Second)
	if err != nil {
		return nil, err
	}
	var data struct {
		Results []itunesResult `json:"results"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("itunes lookup decode: %w", err)
	}
	return data.Results, nil
}

func (l *linkResolver) resolveApple(ctx context.Context, u string) (Canonical, bool) {
	albumID, trackID := appleIDs(u)
	if albumID == "" && trackID == "" {
		return Canonical{}, false
	}
	target, entity := trackID, "song"
	if target == "" {
		target, entity = albumID, "album"
	}
	results, err := l.itunesLookupByID(ctx, target, entity)
	if err != nil || len(results) == 0 {
		return Canonical{}, false
	}
	if trackID != "" {
		track := results[0]
		for _, r := range results {
			if r.WrapperType == "track" {
				track = r
				break
			}
		}
		if track.ArtistName == "" || track.TrackName == "" {
			return Canonical{}, false
		}
		id, ok := l.deezerFind(ctx, "track", track.ArtistName, track.TrackName)
		if !ok {
			return Canonical{}, false
		}
		return Canonical{Kind: "track", DeezerID: id, Title: track.TrackName, Artist: track.ArtistName}, true
	}
	album := results[0]
	if album.ArtistName == "" || album.CollectionName == "" {
		return Canonical{}, false
	}
	id, ok := l.deezerFind(ctx, "album", album.ArtistName, album.CollectionName)
	if !ok {
		return Canonical{}, false
	}
	return Canonical{Kind: "album", DeezerID: id, Title: album.CollectionName, Artist: album.ArtistName}, true
}

func (l *linkResolver) resolveYouTube(ctx context.Context, u string) (Canonical, bool) {
	m := csYouTubeRe.FindStringSubmatch(u)
	if m == nil {
		return Canonical{}, false
	}
	q := url.Values{"format": {"json"}, "url": {"https://www.youtube.com/watch?v=" + m[1]}}
	body, err := l.get(ctx, l.youtubeOEmbed+"?"+q.Encode(), 8*time.Second)
	if err != nil {
		return Canonical{}, false
	}
	var data struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
	}
	if json.Unmarshal(body, &data) != nil {
		return Canonical{}, false
	}
	author := strings.TrimSpace(data.AuthorName)
	title := strings.TrimSpace(csYTJunkRe.ReplaceAllString(data.Title, ""))
	var artist string
	switch {
	case strings.HasSuffix(author, " - Topic"):
		artist = strings.TrimSuffix(author, " - Topic")
	case strings.Contains(title, " - "):
		artist, title, _ = strings.Cut(title, " - ")
	case strings.HasSuffix(author, "VEVO"):
		// VEVO channels glue the name: "TomWaitsVEVO" -> "Tom Waits".
		artist = csCamelRe.ReplaceAllString(strings.TrimSuffix(author, "VEVO"), "$1 $2")
	default:
		artist = author
	}
	artist, title = strings.TrimSpace(artist), strings.TrimSpace(title)
	if artist == "" || title == "" {
		return Canonical{}, false
	}
	id, ok := l.deezerFind(ctx, "track", artist, title)
	if !ok {
		return Canonical{}, false
	}
	return Canonical{Kind: "track", DeezerID: id, Title: title, Artist: artist}, true
}

// deezerFind searches the public Deezer API for artist+title and
// returns the first result's id (music-bot metadata/deezer.py
// find_track_id/find_album_id shape: advanced query first, plain
// query as fallback).
func (l *linkResolver) deezerFind(ctx context.Context, kind, artist, title string) (string, bool) {
	queries := []string{
		fmt.Sprintf(`artist:"%s" %s:"%s"`, artist, kind, title),
		artist + " " + title,
	}
	for _, query := range queries {
		q := url.Values{"q": {query}, "limit": {"1"}}
		body, err := l.get(ctx, l.deezerAPI+"/search/"+kind+"?"+q.Encode(), 8*time.Second)
		if err != nil {
			continue
		}
		var data struct {
			Data []struct {
				ID json.Number `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &data) != nil || len(data.Data) == 0 {
			continue
		}
		if id := data.Data[0].ID.String(); id != "" && id != "0" {
			return id, true
		}
	}
	return "", false
}

// get fetches url with the browser UA and a per-call timeout
// (resolver.py timeouts: Tidal 15s, others 8s, Shazam 5s).
func (l *linkResolver) get(ctx context.Context, rawURL string, timeout time.Duration) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", csBrowserUA)
	req.Header.Set("Accept", "text/html,application/json")
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

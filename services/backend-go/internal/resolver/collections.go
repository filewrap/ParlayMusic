// Typed collection search + discovery + genre browse (port group C
// items 19/22/24: lemonic typed album/playlist search, wavetune
// discovery rails, beetube genre browse). Data source is the public
// Deezer API (no auth, same API the Deezer track search already
// uses): /search/{album,playlist,artist}, /{album,playlist}/{id}/tracks,
// /chart/0/{tracks,albums,artists}, /editorial/0/releases, /genre,
// /chart/{genre_id}/tracks. Lemonic's typed search was Spotify-shaped;
// Deezer is the source Parlay can actually query without credentials,
// and every result is labelled source=deezer — never dressed as
// Spotify. Spotify album/playlist URLs keep their existing path.
package resolver

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Collection is one album/playlist/artist search result or rail card.
type Collection struct {
	Kind       string `json:"kind"` // album|playlist|artist
	ID         string `json:"id"`
	Title      string `json:"title"`
	Artist     string `json:"artist,omitempty"`
	Thumbnail  string `json:"thumbnail,omitempty"`
	URL        string `json:"url,omitempty"`
	TrackCount int    `json:"track_count,omitempty"`
	Source     string `json:"source"`
}

// Genre is one Deezer genre entry.
type Genre struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

// Discovery is the Mini App home rails (wavetune shape, real chart
// data instead of canned "latest"/"trending" text searches).
type Discovery struct {
	Trending []Track      `json:"trending"`
	Latest   []Collection `json:"latest"`
	Albums   []Collection `json:"albums"`
	Artists  []Collection `json:"artists"`
}

type deezerTrackJSON struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Duration int    `json:"duration"`
	Link     string `json:"link"`
	Preview  string `json:"preview"`
	Artist   struct {
		Name string `json:"name"`
	} `json:"artist"`
	Album struct {
		Title   string `json:"title"`
		CoverXL string `json:"cover_xl"`
		Cover   string `json:"cover_big"`
	} `json:"album"`
}

func (d deezerTrackJSON) toTrack() Track {
	t := Track{
		ID: fmt.Sprintf("%d", d.ID), Title: d.Title, Artist: d.Artist.Name,
		Source: string(SourceDeezer), DurationSec: int64(d.Duration),
		DurationStr: FormatDurationStr(d.Duration, false),
		URL:         d.Link, Thumbnail: d.Album.CoverXL, StreamURL: d.Preview,
	}
	if t.Thumbnail == "" {
		t.Thumbnail = d.Album.Cover
	}
	return t
}

type deezerCollectionJSON struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Name      string `json:"name"`
	Link      string `json:"link"`
	CoverXL   string `json:"cover_xl"`
	Cover     string `json:"cover_big"`
	PictureXL string `json:"picture_xl"`
	Picture   string `json:"picture_big"`
	NbTracks  int    `json:"nb_tracks"`
	Artist    struct {
		Name string `json:"name"`
	} `json:"artist"`
	User struct {
		Name string `json:"name"`
	} `json:"user"`
}

func (c deezerCollectionJSON) toCollection(kind string) Collection {
	title := c.Title
	if title == "" {
		title = c.Name
	}
	thumb := c.CoverXL
	if thumb == "" {
		thumb = c.PictureXL
	}
	if thumb == "" {
		thumb = c.Cover
	}
	if thumb == "" {
		thumb = c.Picture
	}
	artist := c.Artist.Name
	if artist == "" {
		artist = c.User.Name
	}
	return Collection{
		Kind: kind, ID: fmt.Sprintf("%d", c.ID), Title: title,
		Artist: artist, Thumbnail: thumb, URL: c.Link,
		TrackCount: c.NbTracks, Source: string(SourceDeezer),
	}
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

// TypedSearch searches one collection kind (album|playlist|artist).
func TypedSearch(ctx context.Context, kind, query string, limit int) ([]Collection, error) {
	if kind != "album" && kind != "playlist" && kind != "artist" {
		return nil, engineUnavailable(SourceDeezer, "typed search kind %q not supported (want album|playlist|artist)", kind)
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, engineUnavailable(SourceDeezer, "empty typed search query")
	}
	limit = clampLimit(limit, 10, 25)
	var data struct {
		Data []deezerCollectionJSON `json:"data"`
	}
	u := deezerAPI + "/search/" + kind + "?q=" + url.QueryEscape(q) + "&limit=" + strconv.Itoa(limit)
	if err := getJSON(ctx, u, nil, &data); err != nil {
		return nil, engineUnavailable(SourceDeezer, "Deezer %s search failed: %v", kind, err)
	}
	out := make([]Collection, 0, len(data.Data))
	for _, item := range data.Data {
		if item.ID == 0 {
			continue
		}
		out = append(out, item.toCollection(kind))
	}
	return out, nil
}

// CollectionTracks returns the track list of one album/playlist
// (artist -> top tracks). Cap 100: download-all/play-all stay bounded.
func CollectionTracks(ctx context.Context, kind, id string, limit int) ([]Track, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, engineUnavailable(SourceDeezer, "collection id is required")
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return nil, engineUnavailable(SourceDeezer, "collection id %q is not a Deezer numeric id", id)
	}
	limit = clampLimit(limit, 50, 100)
	var path string
	switch kind {
	case "album", "playlist":
		path = "/" + kind + "/" + id + "/tracks?limit=" + strconv.Itoa(limit)
	case "artist":
		path = "/artist/" + id + "/top?limit=" + strconv.Itoa(limit)
	default:
		return nil, engineUnavailable(SourceDeezer, "collection kind %q not supported (want album|playlist|artist)", kind)
	}
	var data struct {
		Data []deezerTrackJSON `json:"data"`
	}
	if err := getJSON(ctx, deezerAPI+path, nil, &data); err != nil {
		return nil, engineUnavailable(SourceDeezer, "Deezer %s %s tracks failed: %v", kind, id, err)
	}
	out := make([]Track, 0, len(data.Data))
	for _, item := range data.Data {
		if item.ID == 0 || item.Title == "" {
			continue
		}
		out = append(out, item.toTrack())
	}
	return out, nil
}

// CollectionMeta fetches one album/playlist/artist header (album page).
func CollectionMeta(ctx context.Context, kind, id string) (Collection, error) {
	if kind != "album" && kind != "playlist" && kind != "artist" {
		return Collection{}, engineUnavailable(SourceDeezer, "collection kind %q not supported", kind)
	}
	if _, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err != nil {
		return Collection{}, engineUnavailable(SourceDeezer, "collection id %q is not a Deezer numeric id", id)
	}
	var data deezerCollectionJSON
	if err := getJSON(ctx, deezerAPI+"/"+kind+"/"+strings.TrimSpace(id), nil, &data); err != nil {
		return Collection{}, engineUnavailable(SourceDeezer, "Deezer %s %s lookup failed: %v", kind, id, err)
	}
	if data.ID == 0 {
		return Collection{}, engineUnavailable(SourceDeezer, "Deezer %s %s not found", kind, id)
	}
	return data.toCollection(kind), nil
}

func deezerChartTracks(ctx context.Context, genreID string, limit int) ([]Track, error) {
	var data struct {
		Data []deezerTrackJSON `json:"data"`
	}
	u := deezerAPI + "/chart/" + genreID + "/tracks?limit=" + strconv.Itoa(limit)
	if err := getJSON(ctx, u, nil, &data); err != nil {
		return nil, err
	}
	out := make([]Track, 0, len(data.Data))
	for _, item := range data.Data {
		if item.ID != 0 && item.Title != "" {
			out = append(out, item.toTrack())
		}
	}
	return out, nil
}

func deezerChartCollections(ctx context.Context, path, kind string, limit int) ([]Collection, error) {
	var data struct {
		Data []deezerCollectionJSON `json:"data"`
	}
	u := deezerAPI + path + "?limit=" + strconv.Itoa(limit)
	if err := getJSON(ctx, u, nil, &data); err != nil {
		return nil, err
	}
	out := make([]Collection, 0, len(data.Data))
	for _, item := range data.Data {
		if item.ID != 0 {
			out = append(out, item.toCollection(kind))
		}
	}
	return out, nil
}

// DiscoveryRails fetches the four home rails concurrently. A rail
// that fails comes back empty; all four failing is an error naming
// the first failure (never a faked empty home).
func DiscoveryRails(ctx context.Context, limit int) (Discovery, error) {
	limit = clampLimit(limit, 10, 25)
	var d Discovery
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	wg.Add(4)
	go func() {
		defer wg.Done()
		tracks, err := deezerChartTracks(ctx, "0", limit)
		if err != nil {
			fail(err)
			return
		}
		mu.Lock()
		d.Trending = tracks
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		cols, err := deezerChartCollections(ctx, "/editorial/0/releases", "album", limit)
		if err != nil {
			fail(err)
			return
		}
		mu.Lock()
		d.Latest = cols
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		cols, err := deezerChartCollections(ctx, "/chart/0/albums", "album", limit)
		if err != nil {
			fail(err)
			return
		}
		mu.Lock()
		d.Albums = cols
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		cols, err := deezerChartCollections(ctx, "/chart/0/artists", "artist", limit)
		if err != nil {
			fail(err)
			return
		}
		mu.Lock()
		d.Artists = cols
		mu.Unlock()
	}()
	wg.Wait()
	if len(d.Trending) == 0 && len(d.Latest) == 0 && len(d.Albums) == 0 && len(d.Artists) == 0 {
		if firstErr != nil {
			return Discovery{}, engineUnavailable(SourceDeezer, "discovery rails failed: %v", firstErr)
		}
		return Discovery{}, engineUnavailable(SourceDeezer, "discovery rails returned nothing")
	}
	if d.Trending == nil {
		d.Trending = []Track{}
	}
	if d.Latest == nil {
		d.Latest = []Collection{}
	}
	if d.Albums == nil {
		d.Albums = []Collection{}
	}
	if d.Artists == nil {
		d.Artists = []Collection{}
	}
	return d, nil
}

// Genres lists Deezer genres (id 0 "All" dropped — it is not a genre).
func Genres(ctx context.Context) ([]Genre, error) {
	var data struct {
		Data []struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			PictureXL string `json:"picture_xl"`
			Picture   string `json:"picture_big"`
		} `json:"data"`
	}
	if err := getJSON(ctx, deezerAPI+"/genre", nil, &data); err != nil {
		return nil, engineUnavailable(SourceDeezer, "Deezer genre list failed: %v", err)
	}
	out := make([]Genre, 0, len(data.Data))
	for _, g := range data.Data {
		if g.ID == 0 || g.Name == "" {
			continue
		}
		thumb := g.PictureXL
		if thumb == "" {
			thumb = g.Picture
		}
		out = append(out, Genre{ID: fmt.Sprintf("%d", g.ID), Name: g.Name, Thumbnail: thumb})
	}
	return out, nil
}

// GenreTracks returns the chart tracks for one genre (beetube
// latest-by-genre shape, Deezer chart data).
func GenreTracks(ctx context.Context, genreID string, limit int) ([]Track, error) {
	if _, err := strconv.ParseInt(strings.TrimSpace(genreID), 10, 64); err != nil {
		return nil, engineUnavailable(SourceDeezer, "genre id %q is not numeric", genreID)
	}
	limit = clampLimit(limit, 20, 50)
	tracks, err := deezerChartTracks(ctx, strings.TrimSpace(genreID), limit)
	if err != nil {
		return nil, engineUnavailable(SourceDeezer, "Deezer genre %s chart failed: %v", genreID, err)
	}
	return tracks, nil
}

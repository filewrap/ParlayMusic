package resolver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// linkFixture serves every cross-service endpoint from one
// httptest server, routed by path prefix.
func linkFixture(t *testing.T) *linkResolver {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search/track", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":3135556,"title":"Gerua"}]}`)
	})
	mux.HandleFunc("/search/album", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":12047952,"title":"Dilwale"}]}`)
	})
	mux.HandleFunc("/lookup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("entity") == "album" {
			fmt.Fprint(w, `{"results":[{"wrapperType":"collection","collectionName":"Dilwale","artistName":"Pritam"}]}`)
			return
		}
		fmt.Fprint(w, `{"results":[{"wrapperType":"track","kind":"song","trackName":"Gerua","artistName":"Arijit Singh","collectionName":"Dilwale","trackTimeMillis":285000,"artworkUrl100":"https://example.com/a.jpg"}]}`)
	})
	mux.HandleFunc("/embed/track/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"state":{"data":{"entity":{"name":"Gerua","artists":[{"name":"Arijit Singh"}]}}}}}}</script>`)
	})
	mux.HandleFunc("/oembed", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"title":"Gerua (Official Music Video)","author_name":"Arijit Singh - Topic"}`)
	})
	mux.HandleFunc("/discovery/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"hub":{"actions":[{"type":"applemusicplay","id":"1440817898"}]}}`)
	})
	mux.HandleFunc("/tidal/track/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><meta property="og:title" content="Arijit Singh - Gerua"></head></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	l := newLinkResolver()
	l.deezerAPI = srv.URL
	l.itunesAPI = srv.URL
	l.spotifyEmbed = srv.URL + "/embed"
	l.youtubeOEmbed = srv.URL + "/oembed"
	l.shazamDiscovery = srv.URL + "/discovery"
	l.tidalBase = srv.URL + "/tidal"
	return l
}

func TestResolveLinkDirectDeezer(t *testing.T) {
	l := newLinkResolver()
	c, err := l.resolve(context.Background(), "https://www.deezer.com/us/track/3135556")
	if err != nil || c.Kind != "track" || c.DeezerID != "3135556" || c.Source != "deezer" {
		t.Fatalf("direct deezer: %+v err=%v", c, err)
	}
}

func TestResolveLinkPlatforms(t *testing.T) {
	l := linkFixture(t)
	cases := []struct{ url, kind, id, source string }{
		{"https://tidal.com/browse/track/12345678", "track", "3135556", "tidal"},
		{"https://open.spotify.com/track/4uLU6hMCjMI75M1A2tKUQC", "track", "3135556", "spotify"},
		{"https://music.apple.com/us/album/dilwale/1440817898?i=1440817900", "track", "3135556", "apple"},
		{"https://music.apple.com/us/song/gerua/1440817900", "track", "3135556", "apple"},
		{"https://music.apple.com/us/album/dilwale/1440817898", "album", "12047952", "apple"},
		{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "track", "3135556", "youtube"},
		{"https://www.shazam.com/song/1440817900/gerua", "track", "3135556", "shazam"},
		{"https://www.shazam.com/track/12345", "track", "3135556", "shazam"},
	}
	for _, tc := range cases {
		c, err := l.resolve(context.Background(), tc.url)
		if err != nil {
			t.Errorf("%s: %v", tc.url, err)
			continue
		}
		if c.Kind != tc.kind || c.DeezerID != tc.id || c.Source != tc.source {
			t.Errorf("%s: got %+v want kind=%s id=%s source=%s", tc.url, c, tc.kind, tc.id, tc.source)
		}
		if c.Title == "" || c.Artist == "" {
			t.Errorf("%s: metadata missing in %+v", tc.url, c)
		}
	}
}

func TestResolveLinkUnknown(t *testing.T) {
	l := linkFixture(t)
	if _, err := l.resolve(context.Background(), "https://example.com/song/1"); err == nil {
		t.Fatal("unknown link must error honestly")
	}
}

func TestClassifyTidalShazamSoundCloudShort(t *testing.T) {
	cases := map[string]Source{
		"https://tidal.com/track/123":           SourceTidal,
		"https://listen.tidal.com/album/456":    SourceTidal,
		"https://www.shazam.com/song/789/gerua": SourceShazam,
		"https://on.soundcloud.com/abc123":      SourceSoundCloud,
		"https://music.apple.com/us/song/x/123": SourceApple,
		"https://soundcloud.com/artist/track":   SourceSoundCloud,
	}
	for q, want := range cases {
		if got := ClassifyQuery(q); got != want {
			t.Errorf("ClassifyQuery(%q)=%s want %s", q, got, want)
		}
	}
}

func TestAppleResolverITunesFirst(t *testing.T) {
	ap := NewAppleResolver(nil) // yt-dlp must not be touched
	ap.links = linkFixture(t)
	track, err := ap.Resolve(context.Background(),
		"https://music.apple.com/us/album/dilwale/1440817898?i=1440817900")
	if err != nil {
		t.Fatal(err)
	}
	if track.Title != "Gerua" || track.Artist != "Arijit Singh" ||
		track.Album != "Dilwale" || track.DurationSec != 285 ||
		track.StreamURL != "" || track.Source != "apple" {
		t.Fatalf("apple track: %+v", track)
	}
}

func TestTidalResolverMetadata(t *testing.T) {
	td := NewTidalResolver()
	td.links = linkFixture(t)
	// tidalBase rewrites the scrape target in tests.
	track, err := td.Resolve(context.Background(), "https://tidal.com/browse/track/12345678")
	if err != nil {
		t.Fatal(err)
	}
	if track.Title != "Gerua" || track.Artist != "Arijit Singh" ||
		track.StreamURL != "" || track.Source != "tidal" ||
		!strings.HasPrefix(track.ID, "tidal:") {
		t.Fatalf("tidal track: %+v", track)
	}
	if _, err := td.Resolve(context.Background(), "gerua"); err == nil {
		t.Fatal("non-link tidal query must error")
	}
}

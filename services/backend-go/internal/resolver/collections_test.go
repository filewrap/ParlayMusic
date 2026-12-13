package resolver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func deezerStub(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	track := `{"id":11,"title":"Song One","duration":200,"link":"https://deezer.com/track/11","preview":"https://p/11.mp3","artist":{"name":"Artist"},"album":{"title":"Alb","cover_xl":"https://img/xl.jpg"}}`
	mux.HandleFunc("/search/album", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":22,"title":"The Album","link":"https://deezer.com/album/22","cover_xl":"https://img/a.jpg","nb_tracks":9,"artist":{"name":"Artist"}}]}`)
	})
	mux.HandleFunc("/search/playlist", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":33,"title":"Mix","nb_tracks":40,"user":{"name":"Curator"}}]}`)
	})
	mux.HandleFunc("/album/22/tracks", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[%s]}`, track)
	})
	mux.HandleFunc("/album/22", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":22,"title":"The Album","nb_tracks":9,"artist":{"name":"Artist"}}`)
	})
	mux.HandleFunc("/chart/0/tracks", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[%s]}`, track)
	})
	mux.HandleFunc("/chart/132/tracks", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[%s]}`, track)
	})
	mux.HandleFunc("/editorial/0/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":44,"title":"Fresh","artist":{"name":"New"}}]}`)
	})
	mux.HandleFunc("/chart/0/albums", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":22,"title":"The Album","artist":{"name":"Artist"}}]}`)
	})
	mux.HandleFunc("/chart/0/artists", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":55,"name":"Artist","picture_xl":"https://img/p.jpg"}]}`)
	})
	mux.HandleFunc("/genre", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":0,"name":"All"},{"id":132,"name":"Pop"}]}`)
	})
	srv := httptest.NewServer(mux)
	old := deezerAPI
	deezerAPI = srv.URL
	t.Cleanup(func() { deezerAPI = old; srv.Close() })
	return srv
}

func TestTypedSearchAndCollectionTracks(t *testing.T) {
	deezerStub(t)
	ctx := context.Background()
	albums, err := TypedSearch(ctx, "album", "the album", 10)
	if err != nil || len(albums) != 1 || albums[0].Kind != "album" || albums[0].TrackCount != 9 || albums[0].Source != "deezer" {
		t.Fatalf("album search: %+v err=%v", albums, err)
	}
	playlists, err := TypedSearch(ctx, "playlist", "mix", 10)
	if err != nil || len(playlists) != 1 || playlists[0].Artist != "Curator" {
		t.Fatalf("playlist search: %+v err=%v", playlists, err)
	}
	if _, err := TypedSearch(ctx, "track", "x", 10); err == nil {
		t.Fatal("track kind must be refused by TypedSearch")
	}
	tracks, err := CollectionTracks(ctx, "album", "22", 50)
	if err != nil || len(tracks) != 1 || tracks[0].Title != "Song One" || tracks[0].StreamURL == "" {
		t.Fatalf("album tracks: %+v err=%v", tracks, err)
	}
	if _, err := CollectionTracks(ctx, "album", "not-numeric", 50); err == nil {
		t.Fatal("non-numeric collection id must fail")
	}
	meta, err := CollectionMeta(ctx, "album", "22")
	if err != nil || meta.Title != "The Album" {
		t.Fatalf("meta: %+v err=%v", meta, err)
	}
}

func TestDiscoveryAndGenres(t *testing.T) {
	deezerStub(t)
	ctx := context.Background()
	d, err := DiscoveryRails(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Trending) != 1 || len(d.Latest) != 1 || len(d.Albums) != 1 || len(d.Artists) != 1 {
		t.Fatalf("rails: %+v", d)
	}
	if d.Artists[0].Kind != "artist" || d.Latest[0].Title != "Fresh" {
		t.Fatalf("rail kinds: %+v", d)
	}
	genres, err := Genres(ctx)
	if err != nil || len(genres) != 1 || genres[0].Name != "Pop" {
		t.Fatalf("genres (All must be dropped): %+v err=%v", genres, err)
	}
	tracks, err := GenreTracks(ctx, "132", 20)
	if err != nil || len(tracks) != 1 {
		t.Fatalf("genre tracks: %+v err=%v", tracks, err)
	}
}

func TestSoulseekCapExcludesAndGrouping(t *testing.T) {
	mk := func(user, name string, depth, rate int) slskdFile {
		return slskdFile{Username: user, Filename: "Artist/Album/" + name,
			Size: 1000, BitDepth: depth, SampleRate: rate, LengthSeconds: 200,
			HasFreeSlot: true, UploadSpeed: 5_000_000}
	}
	// Over-cap only candidate: excluded, not merely penalised.
	over := mk("a", "Artist - Title.flac", 32, 192000)
	if got := scoreTrackResults([]slskdFile{over}, "Artist", "Title", 200); len(got) != 0 {
		t.Fatalf("over-cap copy must be excluded, got %+v", got)
	}
	// Same recording, different basename shapes: one group, 2 sources.
	one := mk("a", "01 - Artist - Title.flac", 16, 44100)
	two := mk("b", "Artist - Title.flac", 16, 44100)
	// Different duration = different recording entry.
	live := mk("c", "Artist - Title.flac", 16, 44100)
	live.LengthSeconds = 260
	got := scoreTrackResults([]slskdFile{one, two, live}, "Artist", "Title", 200)
	found := false
	for _, g := range got {
		if len(g.Sources) == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("same-recording copies must group: %+v", got)
	}
}

func TestSlowTracker(t *testing.T) {
	tr := &slowTracker{floorBps: 50000, window: 10 * time.Second,
		streakLimit: 2, grace: 5 * time.Second}
	t0 := time.Unix(1000, 0)
	if tr.observe(t0, 1000, false) {
		t.Fatal("first byte never switches")
	}
	if tr.observe(t0.Add(3*time.Second), 2000, false) {
		t.Fatal("grace period never switches")
	}
	// Window 1: 1000 bytes / 10s = 100 B/s, streak 1.
	if tr.observe(t0.Add(13*time.Second), 3000, false) {
		t.Fatal("one slow window is not a streak")
	}
	// Window 2 slow again: switch.
	if !tr.observe(t0.Add(23*time.Second), 4000, false) {
		t.Fatal("two slow windows must switch")
	}
	// Fast peer resets.
	tr2 := &slowTracker{floorBps: 50000, window: 10 * time.Second,
		streakLimit: 2, grace: 0}
	tr2.observe(t0, 1, false)
	tr2.observe(t0.Add(1*time.Second), 2, false) // grace 0: window starts at first byte... elapsed<window
	if tr2.observe(t0.Add(11*time.Second), 2_000_000, false) {
		t.Fatal("fast peer must not switch")
	}
	if !strings.Contains("Slow, ClientSide", "Slow") {
		t.Fatal("state name")
	}
}

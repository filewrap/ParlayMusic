package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parlay/backend-go/internal/uds"
)

func fakeCanonicalServers(t *testing.T) {
	t.Helper()
	deezer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/album"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
				{"id": 999, "title": "Homogenic", "artist": map[string]any{"name": "Wrong Artist"}},
				{"id": 123, "title": "Homogenic", "artist": map[string]any{"name": "Björk"}},
			}})
		case r.URL.Path == "/album/123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 123, "title": "Homogenic", "release_date": "1997-09-20",
				"nb_tracks": 2,
				"artist":    map[string]any{"name": "Björk"},
				"genres":    map[string]any{"data": []map[string]any{{"name": "Electronic"}}},
				"tracks": map[string]any{"data": []map[string]any{
					{"title": "Hunter", "duration": 252, "track_position": 1,
						"artist": map[string]any{"name": "Björk"}},
					{"title": "Jóga", "duration": 305, "track_position": 2,
						"artist": map[string]any{"name": "Björk"}},
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	lrclib := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plainLyrics": "All these accidents", "instrumental": false,
		})
	}))
	oldD, oldL := deezerAPIBase, lrclibAPIBase
	deezerAPIBase, lrclibAPIBase = deezer.URL, lrclib.URL
	t.Cleanup(func() {
		deezerAPIBase, lrclibAPIBase = oldD, oldL
		deezer.Close()
		lrclib.Close()
	})
}

func TestCanonicalProposal(t *testing.T) {
	fakeCanonicalServers(t)
	cache := &canonicalCache{}
	meta := cache.canonicalFor(context.Background(), browseTrack{
		Title: "Jóga", Artist: "Björk", Album: "Homogenic",
	}, true)
	if meta == nil {
		t.Fatal("no canonical meta")
	}
	if meta.Genre != "Electronic" || meta.Year != "1997" ||
		meta.Track != "2/2" || meta.Lyrics != "All these accidents" ||
		meta.AlbumID != 123 {
		t.Fatalf("meta = %+v", meta)
	}
	// Retag replace: canonical wins; existing comment preserved.
	current := Tags{Title: "joga", Genre: "Wrong", Comment: "peer credit"}
	proposed := applyCanonical(current, current, meta, true)
	if proposed.Title != "Jóga" || proposed.Genre != "Electronic" ||
		proposed.Comment != "peer credit" || proposed.Track != "2/2" {
		t.Fatalf("proposed = %+v", proposed)
	}
	// Maintain fill: existing genre kept, gaps filled, comment
	// anchor only when empty.
	current2 := Tags{Genre: "Mine"}
	proposed2 := applyCanonical(current2, current2, meta, false)
	if proposed2.Genre != "Mine" || proposed2.Year != "1997" ||
		proposed2.Comment != "deezer:album:123" {
		t.Fatalf("fill proposed = %+v", proposed2)
	}
}

func TestCanonicalMissFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	}))
	defer srv.Close()
	old := deezerAPIBase
	deezerAPIBase = srv.URL
	defer func() { deezerAPIBase = old }()
	cache := &canonicalCache{}
	if meta := cache.canonicalFor(context.Background(), browseTrack{
		Title: "X", Artist: "Y", Album: "Z",
	}, false); meta != nil {
		t.Fatalf("miss returned %+v", meta)
	}
}

func TestLastfmNoiseFilter(t *testing.T) {
	for _, tag := range []string{"seen live", "1997", "best of 90s",
		"favourite songs", "aaaaa", "Björk", "Homogenic", "spotify"} {
		if !lastfmIsNoise(tag, "Björk", "Homogenic") {
			t.Errorf("%q not noise", tag)
		}
	}
	for _, tag := range []string{"trip hop", "90s", "electronica"} {
		if lastfmIsNoise(tag, "Björk", "Homogenic") {
			t.Errorf("%q wrongly noise", tag)
		}
	}
	if got := normalizeGenreTag("90s trip hop"); got != "90s Trip Hop" {
		t.Fatalf("normalize = %q", got)
	}
}

func TestPreviewScopeStrictAndNotConsumedOnRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(path, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	svc := &Service{}
	p := &tagPreview{
		ID: "testpreview1", Kind: "retag", Scope: "111",
		ExpiresAt: time.Now().Add(time.Hour),
		Files: []previewFile{{
			Path: path, Title: "x",
			Current: Tags{}, Proposed: Tags{Title: "x"},
			Changes: []string{"title"},
			size:    st.Size(), mtime: st.ModTime().UnixNano(),
		}},
	}
	svc.storePreview(p, "111")
	defer svc.dropPreview(p.ID)
	mkReq := func(scope string) uds.Request {
		payload, _ := json.Marshal(map[string]any{
			"preview_id": p.ID, "scope": scope,
		})
		return uds.Request{Payload: payload}
	}
	// Omitted scope cannot apply another scope's preview.
	if _, err := svc.applyPreview("retag", mkReq("")); err == nil {
		t.Fatal("empty scope applied scoped preview")
	}
	// Wrong scope refused, preview survives both refusals.
	if _, err := svc.applyPreview("retag", mkReq("222")); err == nil {
		t.Fatal("wrong scope applied preview")
	}
	// Changed file: refusal keeps the preview.
	if err := os.WriteFile(path, []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.applyPreview("retag", mkReq("111")); err == nil {
		t.Fatal("changed file applied")
	}
	sharedPreviewMu.Lock()
	_, still := sharedPreviews[p.ID]
	sharedPreviewMu.Unlock()
	if !still {
		t.Fatal("preview consumed by transient refusal")
	}
}

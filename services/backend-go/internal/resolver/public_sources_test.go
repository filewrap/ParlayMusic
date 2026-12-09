package resolver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeInvidious(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			fmt.Fprint(w, `[{"videoId":"dQw4w9WgXcQ","title":"Song","author":"Artist","lengthSeconds":213,"liveNow":false},{"videoId":"live1234567","title":"Live","liveNow":true}]`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/videos/"):
			if r.URL.Query().Get("local") != "true" {
				t.Errorf("invidious stream must request local=true proxying")
			}
			fmt.Fprint(w, `{"title":"Song","author":"Artist","lengthSeconds":213,"adaptiveFormats":[{"type":"video/mp4","url":"https://x/v","bitrate":"1000000"},{"type":"audio/webm","url":"/proxy/low","bitrate":"64000"},{"type":"audio/webm","url":"/proxy/high","bitrate":160000}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func fakePiped(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search":
			fmt.Fprint(w, `{"items":[{"url":"/watch?v=dQw4w9WgXcQ","title":"Song","uploaderName":"Artist","duration":213}]}`)
		case strings.HasPrefix(r.URL.Path, "/streams/"):
			fmt.Fprint(w, `{"title":"Song","uploader":"Artist","duration":213,"audioStreams":[{"url":"https://piped.example/low","bitrate":64000},{"url":"https://piped.example/high","bitrate":"160000"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestPublicDisabledWithoutInstances(t *testing.T) {
	p := NewPublicResolverWithInstances(nil, nil, nil)
	if p.Enabled() {
		t.Fatal("no instances must mean disabled (config-gated, no defaults)")
	}
	if _, err := p.Resolve(context.Background(), "dQw4w9WgXcQ"); !IsMissingCredential(err) {
		t.Fatalf("disabled resolve err = %v, want missing-credential naming env", err)
	}
}

func TestPublicInvidiousResolveAndSearch(t *testing.T) {
	srv := fakeInvidious(t)
	defer srv.Close()
	p := NewPublicResolverWithInstances([]string{srv.URL}, nil, srv.Client())
	track, err := p.Resolve(context.Background(), "public:https://www.youtube.com/watch?v=dQw4w9WgXcQ")
	if err != nil {
		t.Fatal(err)
	}
	if track.Source != "youtube" || track.ID != "dQw4w9WgXcQ" || track.DurationSec != 213 {
		t.Fatalf("track = %+v", track)
	}
	if track.StreamURL != srv.URL+"/proxy/high" {
		t.Fatalf("stream = %q, want best-bitrate relative URL absolutised", track.StreamURL)
	}
	tracks, err := p.Search(context.Background(), "song", 5)
	if err != nil || len(tracks) != 1 || tracks[0].Title != "Song" {
		t.Fatalf("search = %v, %v (live result must be filtered)", tracks, err)
	}
}

func TestPublicRotatesToPipedOnFailure(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "api disabled", http.StatusForbidden)
	}))
	defer dead.Close()
	piped := fakePiped(t)
	defer piped.Close()
	p := NewPublicResolverWithInstances([]string{dead.URL}, []string{piped.URL}, nil)
	track, err := p.ResolveVideoID(context.Background(), "dQw4w9WgXcQ")
	if err != nil {
		t.Fatal(err)
	}
	if track.StreamURL != "https://piped.example/high" {
		t.Fatalf("stream = %q, want piped best bitrate after invidious rotation", track.StreamURL)
	}
}

func TestPublicClassifyAndParse(t *testing.T) {
	for _, q := range []string{"public:x", "invidious:x", "piped:x"} {
		if got := ClassifyQuery(q); got != SourcePublic {
			t.Fatalf("ClassifyQuery(%q) = %s", q, got)
		}
	}
	got := parseInstanceList(" https://a.example/ , notaurl, ftp://b.example, https://c.example ")
	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://c.example" {
		t.Fatalf("parseInstanceList = %v", got)
	}
}

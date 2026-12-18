package resolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type youtubeFixture func(*http.Request) (*http.Response, error)

func (f youtubeFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestOfficialMetadataOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name       string
		codes      []int
		body, code string
		after      bool
	}{
		{"ok", []int{200}, `{"items":[{"id":{"videoId":"abcdefghijk"},"snippet":{"title":"A &amp; B","channelTitle":"C"}}]}`, "", false},
		{"bot-check", []int{403}, "bot check; private-fixture", "denied", false},
		{"quota", []int{403}, `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`, "quota", false},
		{"rate", []int{429}, "", "rate_limited", false}, {"unauthorized", []int{401}, "", "denied", false},
		{"recover", []int{503, 200}, `{"items":[]}`, "", false},
		{"upstream-friction", []int{503}, "", "transient", true},
		{"bounded", []int{503, 503}, "", "transient", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := 0
			y := NewYouTubeResolver(nil)
			y.key = "fixture-only"
			y.wait = func(context.Context) error { return nil }
			y.client.Transport = youtubeFixture(func(r *http.Request) (*http.Response, error) {
				if n >= len(tt.codes) {
					t.Fatal("unexpected extra request")
				}
				if r.URL.Scheme != "https" || r.URL.Host != "www.googleapis.com" || r.URL.Path != "/youtube/v3/search" || r.Header.Get("X-Goog-Api-Key") != y.key || strings.Contains(r.URL.String(), y.key) {
					t.Fatal("invalid metadata request")
				}
				code := tt.codes[n]
				n++
				h := http.Header{}
				if tt.after {
					h.Set("Retry-After", "100")
				}
				return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})
			tracks, err := y.Search(context.Background(), "fixture title", 8)
			if n != len(tt.codes) {
				t.Fatalf("requests %d", n)
			}
			if tt.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				if tt.name == "ok" && (len(tracks) != 1 || tracks[0].StreamURL != "" || tracks[0].Title != "A & B" || tracks[0].URL != "https://www.youtube.com/watch?v=abcdefghijk") {
					t.Fatalf("unexpected %+v", tracks)
				}
				return
			}
			var e *MetadataError
			if !errors.As(err, &e) || e.Code != tt.code || strings.Contains(err.Error(), "fixture") {
				t.Fatalf("unexpected %v", err)
			}
		})
	}
}
func TestDirectPlayerLinkAndLegacyBoundaries(t *testing.T) {
	y := NewYouTubeResolver(nil)
	y.key = ""
	ctx := context.Background()
	y.client.Transport = youtubeFixture(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected upstream request")
		return nil, fmt.Errorf("stop")
	})
	for _, raw := range []string{"abcdefghijk", "https://youtu.be/abcdefghijk", "https://www.youtube.com/watch?t=1&v=abcdefghijk", "https://www.youtube-nocookie.com/embed/abcdefghijk"} {
		tr, err := y.Search(ctx, raw, 1)
		if err != nil || len(tr) != 1 || tr[0].StreamURL != "" || tr[0].URL != "https://www.youtube.com/watch?v=abcdefghijk" {
			t.Fatalf("%s: %+v %v", raw, tr, err)
		}
	}
	for _, raw := range []string{"https://youtube.com.evil.invalid/watch?v=abcdefghijk", "https://evil.invalid/path/youtu.be/abcdefghijk", "https://youtu.be/abcdefghijkl"} {
		if ExtractYouTubeID(raw) != "" {
			t.Fatal(raw)
		}
	}
	if _, err := y.Search(ctx, "Artist name", 5); err == nil {
		t.Fatal("no key was configured")
	}
	r := NewRegistry()
	for _, track := range []Track{{Source: "youtube"}, {Source: "public"}, {Source: "file", StreamURL: "https://r1.googlevideo.com/videoplayback"}, {ID: "youtube:abcdefghijk"}} {
		if !IsYouTubeMedia(track) {
			t.Fatalf("missed %+v", track)
		}
		if _, err := r.ResolveTrack(ctx, track); !errors.Is(err, ErrYouTubePlayerOnly) {
			t.Fatal(err)
		}
		if _, err := r.Download(ctx, track, "", nil); !errors.Is(err, ErrYouTubePlayerOnly) {
			t.Fatal(err)
		}
	}
	if IsYouTubeMedia(Track{Source: "navidrome", URL: "https://library.example/abcdefghijk"}) {
		t.Fatal("blocked unrelated library")
	}
	if _, err := r.YtDlp().DownloadVideo(ctx, "abcdefghijk", "", 720); !errors.Is(err, ErrYouTubePlayerOnly) {
		t.Fatal(err)
	}
	if _, err := r.YtDlp().Extract(ctx, "https://youtu.be/abcdefghijk"); !errors.Is(err, ErrYouTubePlayerOnly) {
		t.Fatal(err)
	}
}

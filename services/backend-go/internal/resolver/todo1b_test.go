package resolver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"parlay/backend-go/internal/store"
)

func testCache(t *testing.T) (*Cache, *time.Time) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now()
	c := NewCacheWithClock(st, time.Hour, func() time.Time { return now })
	return c, &now
}

func TestCacheJanitorCapNegativeMargin(t *testing.T) {
	c, now := testCache(t)
	c.SetMaxEntries(3)
	for i := 0; i < 5; i++ {
		tr := Track{ID: fmt.Sprint(i), Source: "youtube", Title: "T",
			StreamURL: "https://cdn.example.com/x?expire=" +
				fmt.Sprint(now.Add(time.Hour).Unix())}
		if !c.Put(tr) {
			t.Fatalf("put %d rejected", i)
		}
		*now = now.Add(time.Second)
	}
	if removed := c.Prune(); removed != 2 {
		t.Fatalf("prune removed %d, want 2 over cap", removed)
	}
	// Expiry margin: expiring in 10s is a miss.
	soon := Track{ID: "soon", Source: "youtube",
		StreamURL: "https://cdn.example.com/y?expire=" +
			fmt.Sprint(now.Add(10*time.Second).Unix())}
	if c.Put(soon) {
		t.Fatal("put within expiry margin accepted")
	}
	// Negative cache.
	c.PutNegative("dead query", errors.New("no results"), time.Minute)
	if msg, hit := c.GetNegative("dead query"); !hit || msg != "no results" {
		t.Fatalf("negative = %q %v", msg, hit)
	}
	*now = now.Add(2 * time.Minute)
	if _, hit := c.GetNegative("dead query"); hit {
		t.Fatal("negative entry outlived TTL")
	}
	// Janitor sweeps expired even if never re-read.
	*now = now.Add(2 * time.Hour)
	if removed := c.Prune(); removed == 0 {
		t.Fatal("janitor swept nothing after expiry")
	}
}

func TestCacheInvalidateDropsQueryKey(t *testing.T) {
	c, now := testCache(t)
	tr := Track{ID: "abc", Source: "youtube", Title: "Song",
		StreamURL: "https://cdn.example.com/x?expire=" +
			fmt.Sprint(now.Add(time.Hour).Unix())}
	c.PutQuery("song query", tr)
	c.Put(tr)
	if _, hit := c.GetQuery("song query"); !hit {
		t.Fatal("query key miss before invalidate")
	}
	c.DeleteTrack(tr)
	if _, hit := c.GetQuery("song query"); hit {
		t.Fatal("query key survived invalidate (C1)")
	}
	if _, hit := c.Get(CacheKeyForTrack(tr)); hit {
		t.Fatal("track key survived invalidate")
	}
}

type todo1bStub struct {
	src   Source
	calls atomic.Int32
	delay time.Duration
	err   error
	track Track
}

func (s *todo1bStub) Source() Source { return s.src }
func (s *todo1bStub) Resolve(ctx context.Context, q string) (Track, error) {
	s.calls.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.track, s.err
}
func (s *todo1bStub) Search(ctx context.Context, q string, limit int) ([]Track, error) {
	return nil, s.err
}

func TestResolveSingleflightAndNegative(t *testing.T) {
	reg := NewRegistry()
	stub := &todo1bStub{src: SourceYouTube, delay: 50 * time.Millisecond,
		err: errors.New("no results for query")}
	reg.resolvers[SourceYouTube] = stub
	c, _ := testCache(t)
	reg.SetCache(c)
	done := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			_, err := reg.Resolve(context.Background(),
				"https://www.youtube.com/watch?v=abcdefghijk")
			done <- err
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-done; err == nil {
			t.Fatal("resolve unexpectedly succeeded")
		}
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("resolver calls = %d, want 1 (singleflight)", stub.calls.Load())
	}
	// Second resolve served from negative cache, no new call.
	_, _ = reg.Resolve(context.Background(),
		"https://www.youtube.com/watch?v=abcdefghijk")
	if stub.calls.Load() != 1 {
		t.Fatalf("negative cache not served: calls=%d", stub.calls.Load())
	}
}

func TestScoreTrackVersionPenalty(t *testing.T) {
	exact := Track{Title: "Gerua", Artist: "Arijit Singh", DurationSec: 300}
	live := Track{Title: "Gerua (Live)", Artist: "Arijit Singh", DurationSec: 320}
	cover := Track{Title: "Gerua Cover", Artist: "Someone Else", DurationSec: 290}
	q := "Gerua Arijit Singh"
	if ScoreTrack(q, exact) <= ScoreTrack(q, live) {
		t.Fatalf("exact %.2f <= live %.2f", ScoreTrack(q, exact), ScoreTrack(q, live))
	}
	if ScoreTrack(q, exact) <= ScoreTrack(q, cover) {
		t.Fatalf("exact <= cover")
	}
	// Query asking for live must not penalize live.
	if ScoreTrack("Gerua live", live) < ScoreTrack("Gerua live", exact) {
		t.Fatal("live query penalized live version")
	}
	best, _ := bestHit(q, []Track{live, exact})
	if best.Title != "Gerua" {
		t.Fatalf("bestHit = %q", best.Title)
	}
}

func TestLyricsConfidenceAndVariants(t *testing.T) {
	hits := []lrclibHit{
		{TrackName: "Gerua", ArtistName: "Wrong Artist", PlainLyrics: "wrong"},
		{TrackName: "Gerua", ArtistName: "Arijit Singh", SyncedLyrics: "[00:01]right"},
	}
	hit := pickLRCLibHit(hits, "Gerua (From \"Dilwale\")", "Arijit Singh", 0)
	if hit == nil || !strings.Contains(hit.SyncedLyrics, "right") {
		t.Fatalf("pick = %+v", hit)
	}
	if pickLRCLibHit(hits[:1], "Gerua", "Arijit Singh", 0) != nil {
		t.Fatal("wrong-artist same-title accepted")
	}
	vars := titleVariants("Gerua (From Dilwale) feat. X")
	found := false
	for _, v := range vars {
		if v == "Gerua" {
			found = true
		}
	}
	if !found {
		t.Fatalf("variants = %v", vars)
	}
}

func TestLyricsCacheSingleflight(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte(`[{"trackName":"Gerua","artistName":"Arijit Singh","plainLyrics":"la","syncedLyrics":""}]`))
	}))
	defer srv.Close()
	l := NewLyricsResolver(nil)
	l.lrclibBase = srv.URL
	done := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() {
			_, err := l.Lyrics(context.Background(), "Gerua", "Arijit Singh", "")
			done <- err
		}()
	}
	for i := 0; i < 6; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("lrclib calls = %d, want 1", calls.Load())
	}
}

func TestSpotifyLinkExpandAndGuard(t *testing.T) {
	if ClassifyQuery("https://spotify.link/abc123") != SourceSpotify {
		t.Fatal("spotify.link not classified spotify")
	}
	// Redirect to a non-spotify host must be refused.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example.com/track/x")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	// Rewrite spotify.link to the test server via transport.
	client := &http.Client{Transport: rewriteTransport{base: srv.URL}}
	_, err := ExpandSpotifyLink(context.Background(),
		"https://spotify.link/abc123", client)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("evil redirect err = %v", err)
	}
	// Good redirect to open.spotify.com.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location",
			"https://open.spotify.com/track/4uLU6hMCjMI75M1A2tKUQC")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv2.Close()
	client2 := &http.Client{Transport: rewriteTransport{base: srv2.URL}}
	got, err := ExpandSpotifyLink(context.Background(),
		"https://spotify.link/abc123", client2)
	if err != nil || !strings.Contains(got, "/track/4uLU6hMCjMI75M1A2tKUQC") {
		t.Fatalf("expand = %q err=%v", got, err)
	}
	kind, id := spotifyKindID("https://open.spotify.com/intl-hi/album/xyz")
	if kind != "album" || id != "xyz" {
		t.Fatalf("kind/id = %q %q", kind, id)
	}
}

type rewriteTransport struct{ base string }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	base := rt.base
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(base, "http://")
	_ = u
	return http.DefaultTransport.RoundTrip(clone)
}

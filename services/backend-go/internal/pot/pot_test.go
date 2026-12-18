package pot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSidecar serves /ping and /get_pot; mints counts calls and
// each mint returns a distinct token value.
func fakeSidecar(t *testing.T, mints *atomic.Int64) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"server_uptime":1}`)
	})
	mux.HandleFunc("/get_pot", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ContentBinding string `json:"content_binding"`
			BypassCache    bool   `json:"bypass_cache"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode /get_pot body: %v", err)
		}
		if body.ContentBinding == "" {
			t.Errorf("empty content_binding")
		}
		n := mints.Add(1)
		fmt.Fprintf(w, `{"poToken":"tok-%d"}`, n)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestTokenCachesPerVideoAndRefreshBypasses(t *testing.T) {
	var mints atomic.Int64
	c := NewClientWithBaseURL(fakeSidecar(t, &mints).URL)
	ctx := context.Background()

	tok1, err := c.Token(ctx, "dQw4w9WgXcQ")
	if err != nil || tok1 != "tok-1" {
		t.Fatalf("Token = %q, %v; want tok-1", tok1, err)
	}
	tok2, err := c.Token(ctx, "dQw4w9WgXcQ")
	if err != nil || tok2 != tok1 || mints.Load() != 1 {
		t.Fatalf("cached Token = %q, %v, mints=%d; want cache hit", tok2, err, mints.Load())
	}
	tok3, err := c.Refresh(ctx, "dQw4w9WgXcQ")
	if err != nil || tok3 != "tok-2" || mints.Load() != 2 {
		t.Fatalf("Refresh = %q, %v, mints=%d; want fresh mint", tok3, err, mints.Load())
	}
	if got := FormatPlayer(tok3); got != "android_vr.player+tok-2" {
		t.Fatalf("FormatPlayer = %q, want android_vr.player+tok-2", got)
	}
}

func TestStatusReportsAgesMintAndForbidden(t *testing.T) {
	var mints atomic.Int64
	c := NewClientWithBaseURL(fakeSidecar(t, &mints).URL)
	base := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	now := base
	c.now = func() time.Time { return now }
	ctx := context.Background()

	st := c.Status(ctx)
	if !st.SidecarReachable || st.CachedTokens != 0 || st.LastMintAge != -1 || st.LastForbiddenAge != -1 {
		t.Fatalf("empty Status = %+v", st)
	}
	if _, err := c.Token(ctx, "dQw4w9WgXcQ"); err != nil {
		t.Fatal(err)
	}
	now = base.Add(90 * time.Second)
	c.RecordForbidden("dQw4w9WgXcQ", "android_vr", "http_403")
	now = base.Add(150 * time.Second)

	st = c.Status(ctx)
	if st.CachedTokens != 1 || st.NewestTokenAge != 150 || st.OldestTokenAge != 150 {
		t.Errorf("token ages = %+v", st)
	}
	if st.LastMintAge != 150 || st.LastMintVideoID != "dQw4w9WgXcQ" || st.MintSuccesses != 1 {
		t.Errorf("last mint = %+v", st)
	}
	if st.LastForbiddenAge != 60 || st.LastForbiddenVia != "android_vr" ||
		st.LastForbiddenWhy != "http_403" || st.ForbiddenCount != 1 {
		t.Errorf("last 403 = %+v", st)
	}
	// The snapshot must never carry a token value.
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "tok-") {
		t.Errorf("Status JSON leaks a token value: %s", raw)
	}
}

func TestStatusExpiredTokensDropOut(t *testing.T) {
	var mints atomic.Int64
	c := NewClientWithBaseURL(fakeSidecar(t, &mints).URL)
	base := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	now := base
	c.now = func() time.Time { return now }
	if _, err := c.Token(context.Background(), "dQw4w9WgXcQ"); err != nil {
		t.Fatal(err)
	}
	now = base.Add(tokenTTL + time.Second)
	st := c.Status(context.Background())
	if st.CachedTokens != 0 || st.NewestTokenAge != -1 {
		t.Errorf("expired Status = %+v", st)
	}
	if st.LastMintAge != int64((tokenTTL+time.Second)/time.Second) {
		t.Errorf("last mint age after expiry = %d", st.LastMintAge)
	}
}

func TestStatusDeadSidecarDegradesNotFails(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // now unreachable
	c := NewClientWithBaseURL(url)
	st := c.Status(context.Background())
	if st.SidecarReachable || st.SidecarError == "" {
		t.Fatalf("dead sidecar Status = %+v", st)
	}
	if _, err := c.Token(context.Background(), "dQw4w9WgXcQ"); err == nil {
		t.Fatal("Token against dead sidecar: want error")
	}
	st = c.Status(context.Background())
	if st.MintFailures != 1 || st.LastMintError == "" || st.LastMintErrorAt == nil {
		t.Errorf("mint failure bookkeeping = %+v", st)
	}
}

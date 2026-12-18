package resolver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Local, in-process transport only: assert the documented signed handshake
// and operator-visible failure contract without contacting any media service.
type navFixture func(*http.Request) (*http.Response, error)

func (f navFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestNavidromeSignedMetadata(t *testing.T) {
	prev := http.DefaultTransport
	defer func() { http.DefaultTransport = prev }()
	n := NewNavidromeResolver()
	n.base = "https://example.invalid"
	n.user = "fixture-user"
	n.password = "fixture-password"
	for _, status := range []int{200, 403} {
		calls := 0
		http.DefaultTransport = navFixture(func(r *http.Request) (*http.Response, error) {
			calls++
			q := r.URL.Query()
			if q.Get("t") == "" || q.Get("s") == "" || q.Get("u") != n.user || q.Has("p") {
				t.Fatal("wrong Subsonic auth mode")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"subsonic-response":{"status":"ok","version":"1.16.1"}}`)), Header: make(http.Header)}, nil
		})
		version, err := n.Ping(context.Background())
		if calls != 1 {
			t.Fatalf("expected one request, got %d", calls)
		}
		if status == 200 && (err != nil || version != "1.16.1") {
			t.Fatal("signed metadata failed")
		}
		if status == 403 && (err == nil || err.Error() != "Navidrome ping: HTTP 403") {
			t.Fatalf("expected safe status error")
		}
	}
}
func TestNavidromeErrorCodeOnly(t *testing.T) {
	b, _ := json.Marshal(map[string]any{"subsonic-response": map[string]any{"status": "failed", "error": map[string]any{"code": 40, "message": "private upstream diagnostics"}}})
	_, e := navidromeUnwrap(b, "getSong")
	if e == nil || e.Error() != "Navidrome getSong: provider error 40" {
		t.Fatal("expected only provider code")
	}
}

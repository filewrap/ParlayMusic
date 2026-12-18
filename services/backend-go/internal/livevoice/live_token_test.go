package livevoice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokenSourceMintModelAndCache(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("mint method = %s, want POST", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"tok-1","model":"gemini-2.5-flash-native-audio-preview"}`))
	}))
	defer srv.Close()
	src := NewEphemeralTokenSource(srv.URL, TokenSourceOptions{TTL: time.Minute})
	minted, err := src.Token(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if minted.Token != "tok-1" || minted.Model != "gemini-2.5-flash-native-audio-preview" {
		t.Fatalf("minted = %+v (mint-response model must be kept)", minted)
	}
	// Cached: second call does not re-mint.
	if _, err := src.Token(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("mint hits = %d, want 1 (cached)", hits.Load())
	}
	// Force + invalidate re-mint.
	if _, err := src.Token(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	src.Invalidate()
	if _, err := src.Token(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 3 {
		t.Fatalf("mint hits = %d, want 3", hits.Load())
	}
}

func TestTokenSourceErrors(t *testing.T) {
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"nope":true}`))
	}))
	defer missing.Close()
	src := NewEphemeralTokenSource(missing.URL, TokenSourceOptions{})
	if _, err := src.Token(context.Background(), false); err == nil ||
		!strings.Contains(err.Error(), "missing 'token' field") {
		t.Fatalf("err = %v, want missing-field error", err)
	}
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("blocked"))
	}))
	defer forbidden.Close()
	src = NewEphemeralTokenSource(forbidden.URL, TokenSourceOptions{})
	_, err := src.Token(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err = %v, want HTTP 403", err)
	}
	if strings.Contains(err.Error(), forbidden.URL) {
		t.Fatal("error must not carry the mint URL")
	}
}

func TestLoadEnvConfig(t *testing.T) {
	t.Setenv("GEMINI_LIVE_TOKEN_URL", "https://mint.example/x")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "google-key")
	t.Setenv("GEMINI_LIVE_MODEL", "")
	t.Setenv("GEMINI_LIVE_TRANSPORT", "token")
	cfg := LoadEnvConfig("file-key")
	if !cfg.TokenConfigured() || !cfg.APIKeyConfigured() || !cfg.Configured() {
		t.Fatalf("configured flags wrong: %+v", cfg)
	}
	if cfg.APIKey != "google-key" {
		t.Fatal("GOOGLE_API_KEY alias must be honoured")
	}
	if cfg.Model != DefaultModel {
		t.Fatalf("model = %q, want default", cfg.Model)
	}
	if cfg.TransportPref != TransportToken {
		t.Fatalf("transport pref = %q", cfg.TransportPref)
	}
	// GEMINI_API_KEY wins over the alias and the file key.
	t.Setenv("GEMINI_API_KEY", "gemini-key")
	if got := LoadEnvConfig("file-key").APIKey; got != "gemini-key" {
		t.Fatalf("api key precedence wrong: %q", got)
	}
}

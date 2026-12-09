package livevoice

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// EphemeralTokenSource (voice/live_token.py): fetch and cache a
// Gemini Live access token.
//
// The URL-based ("Constrained") Gemini Live transport
// authenticates with an ephemeral access token passed as
// ?access_token=…. A deployment mints these tokens from its own
// endpoint (a simple POST that returns {"token": "…"}); this
// source fetches one, caches it for a configured TTL, and
// refreshes it on demand when the cached token has expired.
//
// Port fix: the mint response may also carry {"model": "…"} —
// the model the token is constrained to. Parlay ignored it and
// could open the session with a model the token rejects (the
// Hermes Luvi lesson). The model is now returned alongside the
// token and respected by the token transport.
//
// Some mint endpoints sit behind Cloudflare bot management,
// which rejects a bare request (HTTP 403) unless it carries
// browser-like headers and the cookies a real page load would
// set. This source therefore sends a browser header set and can
// first "warm up" by GET-ting a page URL through a shared cookie
// jar to collect cookies (notably __cf_bm), which it then
// replays on the token request.
//
// Token values are never logged and never returned over IPC.

// DefaultTokenTTL refreshes a little before Gemini's ~30 minute
// ephemeral-token cap.
const DefaultTokenTTL = 1500 * time.Second

const tokenFetchTimeout = 10 * time.Second

const defaultTokenUserAgent = "Mozilla/5.0 (Linux; Android 16; realme 5s) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Version/4.0 Chrome/150.0.7871.181 Mobile Safari/537.36"

// TokenError is raised when an ephemeral live token cannot be
// fetched.
type TokenError struct{ Msg string }

func (e *TokenError) Error() string { return e.Msg }

// MintedToken is one mint response: the token plus the model it
// is constrained to ("" when the endpoint does not say).
type MintedToken struct {
	Token string
	Model string
}

// EphemeralTokenSource fetches and caches an ephemeral Gemini
// Live token from a mint endpoint.
type EphemeralTokenSource struct {
	url       string
	ttl       time.Duration
	field     string
	method    string
	warmupURL string
	userAgent string
	referer   string
	client    *http.Client // injectable for tests

	mu        sync.Mutex
	cached    MintedToken
	expiresAt time.Time
}

// TokenSourceOptions customizes a token source; zero values take
// the Parlay defaults / env overrides.
type TokenSourceOptions struct {
	TTL       time.Duration
	Field     string // response field holding the token (default "token")
	Method    string // default POST
	WarmupURL string // default GEMINI_LIVE_TOKEN_WARMUP_URL
	UserAgent string // default GEMINI_LIVE_TOKEN_USER_AGENT
	Referer   string // default GEMINI_LIVE_TOKEN_REFERER
	Client    *http.Client
}

// NewEphemeralTokenSource builds a source for the mint endpoint
// URL (from GEMINI_LIVE_TOKEN_URL; never hardcoded).
func NewEphemeralTokenSource(mintURL string, opts TokenSourceOptions) *EphemeralTokenSource {
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}
	field := opts.Field
	if field == "" {
		field = "token"
	}
	method := strings.ToUpper(opts.Method)
	if method == "" {
		method = http.MethodPost
	}
	warmup := opts.WarmupURL
	if warmup == "" {
		warmup = envOrEmpty("GEMINI_LIVE_TOKEN_WARMUP_URL")
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = envOrEmpty("GEMINI_LIVE_TOKEN_USER_AGENT")
	}
	if ua == "" {
		ua = defaultTokenUserAgent
	}
	referer := opts.Referer
	if referer == "" {
		referer = envOrEmpty("GEMINI_LIVE_TOKEN_REFERER")
	}
	return &EphemeralTokenSource{
		url:       mintURL,
		ttl:       ttl,
		field:     field,
		method:    method,
		warmupURL: warmup,
		userAgent: ua,
		referer:   referer,
		client:    opts.Client,
	}
}

func envOrEmpty(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func (s *EphemeralTokenSource) origin() string {
	u, err := url.Parse(s.url)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *EphemeralTokenSource) headers() http.Header {
	origin := s.origin()
	referer := s.referer
	if referer == "" {
		referer = s.warmupURL
	}
	if referer == "" {
		referer = origin + "/"
	}
	h := http.Header{}
	h.Set("User-Agent", s.userAgent)
	h.Set("Accept", "*/*")
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("Origin", origin)
	h.Set("Referer", referer)
	h.Set("X-Requested-With", "com.lnkofficial.luviai")
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Ch-Ua", `"Not;A=Brand";v="8", "Chromium";v="150", "Android WebView";v="150"`)
	h.Set("Sec-Ch-Ua-Mobile", "?1")
	h.Set("Sec-Ch-Ua-Platform", `"Android"`)
	h.Set("Priority", "u=1, i")
	return h
}

func (s *EphemeralTokenSource) httpClient() *http.Client {
	if s.client != nil {
		return s.client
	}
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: tokenFetchTimeout, Jar: jar}
}

func (s *EphemeralTokenSource) fetch(ctx context.Context) (MintedToken, error) {
	client := s.httpClient()
	headers := s.headers()
	if s.warmupURL != "" {
		warm, err := http.NewRequestWithContext(ctx, http.MethodGet, s.warmupURL, nil)
		if err == nil {
			warm.Header = headers.Clone()
			if resp, err := client.Do(warm); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
			} else {
				log.Printf("livevoice: live token warm-up request failed")
			}
		}
	}
	var body io.Reader
	if s.method == http.MethodPost {
		body = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, s.method, s.url, body)
	if err != nil {
		// No err text: it carries the mint URL.
		return MintedToken{}, &TokenError{Msg: "could not fetch live token: invalid mint endpoint"}
	}
	req.Header = headers
	resp, err := client.Do(req)
	if err != nil {
		// No err text: url.Error carries the mint URL.
		return MintedToken{}, &TokenError{Msg: "could not fetch live token: mint endpoint unreachable"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return MintedToken{}, &TokenError{Msg: fmt.Sprintf("could not fetch live token: %v", err)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MintedToken{}, &TokenError{Msg: fmt.Sprintf("could not fetch live token: mint endpoint answered HTTP %d", resp.StatusCode)}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return MintedToken{}, &TokenError{Msg: fmt.Sprintf("could not fetch live token: %v", err)}
	}
	token, _ := payload[s.field].(string)
	if token == "" {
		return MintedToken{}, &TokenError{Msg: fmt.Sprintf("live token response missing '%s' field", s.field)}
	}
	model, _ := payload["model"].(string)
	return MintedToken{Token: token, Model: strings.TrimSpace(model)}, nil
}

// Token returns a cached token, fetching a fresh one when
// expired or forced.
func (s *EphemeralTokenSource) Token(ctx context.Context, force bool) (MintedToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.cached.Token != "" && time.Now().Before(s.expiresAt) {
		return s.cached, nil
	}
	minted, err := s.fetch(ctx)
	if err != nil {
		return MintedToken{}, err
	}
	s.cached = minted
	s.expiresAt = time.Now().Add(s.ttl)
	return minted, nil
}

// Invalidate forces the next Token call to fetch a fresh token.
func (s *EphemeralTokenSource) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiresAt = time.Time{}
}

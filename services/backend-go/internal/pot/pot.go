// Package pot fetches YouTube proof-of-origin (PO) tokens from the
// bgutil POT sidecar (services: build/bgutil-ytdlp-pot-provider,
// POST /get_pot on 127.0.0.1:4416) and caches one token per video ID.
//
// Minting mechanism (bgutil-ytdlp-pot-provider 2.0.2, server/src/
// session_manager.ts generatePoToken): the sidecar runs YouTube's
// BotGuard JS in Node, calls Google's GenerateIT endpoint, then
// WebPoMinter.mintAsWebsafeString(contentBinding). The token it
// mints is a WEB token — the BotGuard challenge is a web-client
// challenge — so the innertube_context sent with every mint request
// is the WEB client (name/version duplicated here, not imported
// from resolver, to avoid an import cycle). The content binding is
// the VIDEO ID: yt-dlp's pot/utils.py get_webpo_content_binding
// binds PLAYER/SUBS-context tokens to the video id.
//
// Where the token rides: the Go InnerTube player payload
// (resolver.fetchVideo, serviceIntegrityDimensions.poToken — the
// same field yt-dlp sets in _video.py _extract_player_response)
// and the yt-dlp daemon RPC (params.po_token, "android_vr.player+<token>",
// the --po-token CLI format).
//
// visitorData: none is sent on either path (no code evidence it
// is required; see docs/PO-TOKEN.md). Whether adding it changes
// acceptance is part of the VPS verification, not assumed here.
//
// HONEST CAVEATS (2026-11-05): bgutil mints WEB tokens and
// yt-dlp's WEBPO_CLIENTS list does NOT include ANDROID_VR/ANDROID,
// so whether YouTube accepts a web-minted token on an
// ANDROID_VR/ANDROID player request is UNVERIFIED — the sandbox
// check proves attach + still-succeeds, the VPS test is the real
// proof. The bgutil README states a PO token "does not guarantee
// bypassing 403 errors or bot checks" and "does not bypass
// IP-based login restrictions". A missing sidecar never blocks a
// resolve: Token returns "" + error and callers proceed exactly as
// before (one warning line, then silence until the sidecar recovers).
//
// The token VALUE is never logged anywhere in this package.
package pot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Sidecar defaults. PARLAY_POT_URL overrides the base URL (no
// trailing slash); empty disables nothing — a missing sidecar just
// means Token fails and callers resolve without a token.
const (
	defaultBaseURL = "http://127.0.0.1:4416"
	// tokenTTL matches bgutil's TOKEN_TTL default (6h). Tokens
	// minted by the sidecar are also cached server-side per
	// content binding, so a cache hit here usually means a cache
	// hit there too.
	tokenTTL = 6 * time.Hour
	// fetchTimeout bounds one mint attempt. A fresh mint runs
	// BotGuard + GenerateIT (seconds, slower the first time);
	// a refused connection fails immediately.
	fetchTimeout = 60 * time.Second
)

// The WEB client identity the token is minted for (bgutil mints
// web tokens; keep in sync with resolver.innerTubeWeb/Ver).
const (
	mintClientName    = "WEB"
	mintClientVersion = "2.20250101.01.00"
)

type cachedToken struct {
	token     string
	mintedAt  time.Time
	expiresAt time.Time
}

// Client is a bgutil /get_pot client with a per-video-ID cache.
// It also records the health facts po.status reports (last mint,
// last 403/LOGIN_REQUIRED, mint success/failure counts) — never a
// token value.
type Client struct {
	baseURL string
	http    *http.Client
	now     func() time.Time

	mu         sync.Mutex
	cache      map[string]cachedToken
	downLogged bool

	lastMintAt      time.Time
	lastMintVideoID string
	mintSuccesses   int64
	mintFailures    int64
	lastMintError   string
	lastMintErrorAt time.Time

	lastForbiddenAt      time.Time
	lastForbiddenVideoID string
	lastForbiddenPath    string // "android_vr" | "ytdlp_daemon"
	lastForbiddenKind    string // "http_403" | "login_required"
	forbiddenCount       int64
}

// NewClient builds a client for the sidecar at PARLAY_POT_URL (or
// the 127.0.0.1:4416 default). It dials nothing until Token is
// called.
func NewClient() *Client {
	base := strings.TrimSpace(os.Getenv("PARLAY_POT_URL"))
	if base == "" {
		base = defaultBaseURL
	}
	return NewClientWithBaseURL(base)
}

// NewClientWithBaseURL builds a client for an explicit sidecar
// base URL (tests point it at an httptest server).
func NewClientWithBaseURL(base string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(base), "/"),
		http:    &http.Client{Timeout: fetchTimeout},
		now:     time.Now,
		cache:   map[string]cachedToken{},
	}
}

// BaseURL returns the sidecar base URL in use.
func (c *Client) BaseURL() string { return c.baseURL }

// Token returns a cached PO token for videoID, minting one through
// the sidecar on a miss. On any failure it returns "" + error; the
// caller resolves without a token.
func (c *Client) Token(ctx context.Context, videoID string) (string, error) {
	return c.token(ctx, videoID, false)
}

// Refresh mints a FRESH token for videoID (bypass_cache: true) and
// replaces the cached one. Callers use it once after a 403 /
// LOGIN_REQUIRED, which is the signature of a stale or rejected
// token.
func (c *Client) Refresh(ctx context.Context, videoID string) (string, error) {
	return c.token(ctx, videoID, true)
}

// FormatPlayer renders a minted token the way yt-dlp expects an
// android_vr player-context token: "android_vr.player+<token>" (the --po-token CLI
// format; see yt_dlp_worker.py).
func FormatPlayer(token string) string {
	return "android_vr.player+" + token
}

func (c *Client) token(ctx context.Context, videoID string, bypassCache bool) (string, error) {
	if videoID == "" {
		return "", fmt.Errorf("pot: empty video id")
	}
	if !bypassCache {
		c.mu.Lock()
		if ent, ok := c.cache[videoID]; ok && c.now().Before(ent.expiresAt) {
			c.mu.Unlock()
			return ent.token, nil
		}
		c.mu.Unlock()
	}
	tok, err := c.mint(ctx, videoID, bypassCache)
	if err != nil {
		c.mu.Lock()
		c.mintFailures++
		c.lastMintError = err.Error()
		c.lastMintErrorAt = c.now()
		c.mu.Unlock()
		c.logDownOnce(err)
		return "", err
	}
	now := c.now()
	c.mu.Lock()
	c.cache[videoID] = cachedToken{token: tok, mintedAt: now, expiresAt: now.Add(tokenTTL)}
	c.downLogged = false
	c.lastMintAt = now
	c.lastMintVideoID = videoID
	c.mintSuccesses++
	c.mu.Unlock()
	if bypassCache {
		log.Printf("pot: refreshed token for video %s (bypass_cache)", videoID)
	} else {
		log.Printf("pot: minted token for video %s (cached 6h)", videoID)
	}
	return tok, nil
}

// mint POSTs one /get_pot request. The request body follows
// bgutil server/src/main.ts:114 — content_binding is the video id
// (PLAYER context), innertube_context is the WEB client the
// BotGuard challenge is minted for.
func (c *Client) mint(ctx context.Context, videoID string, bypassCache bool) (string, error) {
	body, err := json.Marshal(map[string]any{
		"content_binding": videoID,
		"bypass_cache":    bypassCache,
		"innertube_context": map[string]any{"client": map[string]any{
			"clientName":    mintClientName,
			"clientVersion": mintClientVersion,
		}},
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/get_pot", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("pot: sidecar %s unreachable: %w", c.baseURL, err)
	}
	defer resp.Body.Close()
	var out struct {
		PoToken string `json:"poToken"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("pot: sidecar %s bad /get_pot response: %w", c.baseURL, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("pot: sidecar /get_pot HTTP %d: %s", resp.StatusCode, out.Error)
	}
	if out.Error != "" {
		return "", fmt.Errorf("pot: sidecar /get_pot error: %s", out.Error)
	}
	if out.PoToken == "" {
		return "", fmt.Errorf("pot: sidecar returned an empty token")
	}
	return out.PoToken, nil
}

// logDownOnce warns once while the sidecar is unreachable, then
// stays silent until a mint succeeds again — a dead sidecar must
// not spam one line per resolve.
func (c *Client) logDownOnce(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.downLogged {
		return
	}
	c.downLogged = true
	log.Printf("pot: sidecar unreachable, resolving without PO tokens (degraded): %v", err)
}

// Status is the po.status health snapshot. Ages are seconds;
// -1 means "never happened" (no mint / no 403 yet). Timestamps
// are omitted in that case. No token value ever appears here.
type Status struct {
	SidecarURL       string     `json:"sidecar_url"`
	SidecarReachable bool       `json:"sidecar_reachable"`
	SidecarError     string     `json:"sidecar_error,omitempty"`
	CachedTokens     int        `json:"cached_tokens"`
	TokenTTLSeconds  int64      `json:"token_ttl_sec"`
	NewestTokenAge   int64      `json:"newest_token_age_sec"`
	OldestTokenAge   int64      `json:"oldest_token_age_sec"`
	LastMintAt       *time.Time `json:"last_mint_at,omitempty"`
	LastMintAge      int64      `json:"last_mint_age_sec"`
	LastMintVideoID  string     `json:"last_mint_video_id,omitempty"`
	MintSuccesses    int64      `json:"mint_successes"`
	MintFailures     int64      `json:"mint_failures"`
	LastMintError    string     `json:"last_mint_error,omitempty"`
	LastMintErrorAt  *time.Time `json:"last_mint_error_at,omitempty"`
	LastForbiddenAt  *time.Time `json:"last_403_at,omitempty"`
	LastForbiddenAge int64      `json:"last_403_age_sec"`
	LastForbiddenID  string     `json:"last_403_video_id,omitempty"`
	LastForbiddenVia string     `json:"last_403_path,omitempty"`
	LastForbiddenWhy string     `json:"last_403_kind,omitempty"`
	ForbiddenCount   int64      `json:"forbidden_count"`
	// Acceptance: step 9 E2E (2026-12-09, VPS) proved the web-minted
	// token accepted on ANDROID_VR (native player + yt-dlp
	// android_vr.player+ leg, real bytes; tokenless yt-dlp
	// android_vr 403'd). The old mweb leg returned storyboard-only
	// formats token or not and was removed. Re-verify with
	// scripts/verify-po-token.sh after any pin bump.
	Acceptance  string `json:"acceptance"`
	VisitorData string `json:"visitor_data"`
}

// RecordForbidden notes one 403 / LOGIN_REQUIRED seen on a
// token-carrying player path, for po.status. path is
// "android_vr" or "ytdlp_daemon"; kind is "http_403" or
// "login_required". Callers classify; no raw error text (and
// never a token) is stored.
func (c *Client) RecordForbidden(videoID, path, kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastForbiddenAt = c.now()
	c.lastForbiddenVideoID = videoID
	c.lastForbiddenPath = path
	c.lastForbiddenKind = kind
	c.forbiddenCount++
}

// Ping probes the sidecar's GET /ping with a short deadline.
// It mints nothing.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("pot: sidecar %s unreachable: %w", c.baseURL, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("pot: sidecar /ping HTTP %d", resp.StatusCode)
	}
	return nil
}

// Status snapshots the health facts and probes the sidecar.
// The probe is bounded (Ping's 3s); a dead sidecar reports
// reachable=false, it does not fail the action.
func (c *Client) Status(ctx context.Context) Status {
	now := c.now()
	st := Status{
		SidecarURL:       c.baseURL,
		TokenTTLSeconds:  int64(tokenTTL / time.Second),
		NewestTokenAge:   -1,
		OldestTokenAge:   -1,
		LastMintAge:      -1,
		LastForbiddenAge: -1,
		Acceptance:       "verified_vps_2026-12-09",
		VisitorData:      "not_sent",
	}
	c.mu.Lock()
	for id, ent := range c.cache {
		if !now.Before(ent.expiresAt) {
			delete(c.cache, id)
			continue
		}
		age := int64(now.Sub(ent.mintedAt) / time.Second)
		if st.NewestTokenAge < 0 || age < st.NewestTokenAge {
			st.NewestTokenAge = age
		}
		if age > st.OldestTokenAge {
			st.OldestTokenAge = age
		}
		st.CachedTokens++
	}
	if !c.lastMintAt.IsZero() {
		t := c.lastMintAt
		st.LastMintAt = &t
		st.LastMintAge = int64(now.Sub(t) / time.Second)
		st.LastMintVideoID = c.lastMintVideoID
	}
	st.MintSuccesses = c.mintSuccesses
	st.MintFailures = c.mintFailures
	st.LastMintError = c.lastMintError
	if !c.lastMintErrorAt.IsZero() {
		t := c.lastMintErrorAt
		st.LastMintErrorAt = &t
	}
	if !c.lastForbiddenAt.IsZero() {
		t := c.lastForbiddenAt
		st.LastForbiddenAt = &t
		st.LastForbiddenAge = int64(now.Sub(t) / time.Second)
		st.LastForbiddenID = c.lastForbiddenVideoID
		st.LastForbiddenVia = c.lastForbiddenPath
		st.LastForbiddenWhy = c.lastForbiddenKind
	}
	st.ForbiddenCount = c.forbiddenCount
	c.mu.Unlock()
	if err := c.Ping(ctx); err != nil {
		st.SidecarError = err.Error()
	} else {
		st.SidecarReachable = true
	}
	return st
}

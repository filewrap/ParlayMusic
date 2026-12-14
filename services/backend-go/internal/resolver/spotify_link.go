package resolver

// spotify.link short links (TODO1-B, deep-audit D13): the form
// Spotify's own share button produces. Ported mechanism:
// telegram-music-bot spotify.rs:99-112 — follow redirects with
// a hop cap, stop at a spotify.com host, extract kind/id.
// SSRF guard: the initial host must be exactly spotify.link and
// every redirect hop must stay on spotify.link / *.spotify.com
// over https; anything else is refused, never fetched.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const spotifyLinkMaxHops = 5

// IsSpotifyLink reports whether query is a spotify.link URL.
func IsSpotifyLink(query string) bool {
	u, err := url.Parse(strings.TrimSpace(query))
	return err == nil && strings.EqualFold(u.Hostname(), "spotify.link")
}

func spotifyHostAllowed(host string) bool {
	host = strings.ToLower(host)
	return host == "spotify.link" || host == "spotify.com" ||
		strings.HasSuffix(host, ".spotify.com")
}

// ExpandSpotifyLink resolves a spotify.link short URL to its
// canonical open.spotify.com URL. client is a test seam (nil =
// default); redirects are followed manually, never by the
// client's policy.
func ExpandSpotifyLink(ctx context.Context, raw string, client *http.Client) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Hostname(), "spotify.link") {
		return "", fmt.Errorf("spotify: not a spotify.link URL: %q", raw)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("spotify: spotify.link with scheme %q refused", u.Scheme)
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// Manual redirect walk: clone so we never mutate caller's client.
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	current := u.String()
	for hop := 0; hop <= spotifyLinkMaxHops; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "Parlay/1.0")
		resp, err := c.Do(req)
		if err != nil {
			return "", fmt.Errorf("spotify: expand spotify.link: %w", err)
		}
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			// Landed: accept only a spotify.com URL.
			final, perr := url.Parse(current)
			if perr == nil && spotifyHostAllowed(final.Hostname()) &&
				!strings.EqualFold(final.Hostname(), "spotify.link") {
				return current, nil
			}
			return "", fmt.Errorf("spotify: spotify.link expansion ended at %q (HTTP %d)", current, resp.StatusCode)
		}
		next, err := url.Parse(loc)
		if err != nil {
			return "", fmt.Errorf("spotify: bad redirect from spotify.link: %w", err)
		}
		if !next.IsAbs() {
			base, _ := url.Parse(current)
			next = base.ResolveReference(next)
		}
		if next.Scheme != "https" || !spotifyHostAllowed(next.Hostname()) {
			return "", fmt.Errorf("spotify: spotify.link redirect to %q refused (host not spotify.com)", next.Host)
		}
		if strings.HasSuffix(strings.ToLower(next.Hostname()), "spotify.com") &&
			!strings.EqualFold(next.Hostname(), "spotify.link") {
			return next.String(), nil // host stop (ref mechanism)
		}
		current = next.String()
	}
	return "", fmt.Errorf("spotify: spotify.link exceeded %d redirect hops", spotifyLinkMaxHops)
}

// spotifyKindID extracts (kind, id) from an open.spotify.com
// URL or spotify: URI, handling intl-xx locale prefixes.
func spotifyKindID(input string) (string, string) {
	q := strings.TrimSpace(input)
	if strings.HasPrefix(q, "spotify:") {
		parts := strings.Split(q, ":")
		if len(parts) == 3 {
			return parts[1], parts[2]
		}
		return "", ""
	}
	u, err := url.Parse(q)
	if err != nil || !strings.HasSuffix(strings.ToLower(u.Hostname()), "spotify.com") {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 1 && strings.HasPrefix(parts[0], "intl-") {
		parts = parts[1:]
	}
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}
	return "", ""
}

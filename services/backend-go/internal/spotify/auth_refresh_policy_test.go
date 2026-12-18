package spotify

import (
	"errors"
	"io"
	"net/http"
	"parlay/backend-go/internal/uds"
	"strings"
	"testing"
)

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestRefreshInvalidatesOnlyRejectedGrant(t *testing.T) {
	for _, mode := range []string{"automatic", "explicit"} {
		for _, tc := range []struct {
			name    string
			status  int
			body    string
			dropped bool
		}{
			{"revoked", 400, `{"error":"invalid_grant","error_description":"private-marker"}`, true},
			{"rate-limit", 429, `{"error":"invalid_grant"}`, false},
			{"unavailable", 503, "private-marker", false}, {"malformed", 200, `oops`, false},
			{"bad-client", 400, `{"error":"invalid_client","error_description":"private-marker"}`, false},
			{"offline", 0, "", false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				svc, _, _ := testService(t)
				svc.cfg.Backend.SpotifyClientID = "id"
				svc.cfg.Backend.SpotifyClientSecret = "local-fixture"
				svc.cfg.Backend.SpotifyRedirectURI = "https://example.test/callback"
				mustSaveToken(t, svc, 12, "old", "recoverable", 1)
				svc.httpClient.Transport = tokenTransport(func(r *http.Request) (*http.Response, error) {
					if tc.status == 0 {
						return nil, errors.New("temporarily offline")
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header), Request: r}, nil
				})
				var err error
				if mode == "automatic" {
					_, err = svc.refreshIfNeeded(t.Context(), 12)
				} else {
					_, err = svc.handleAuth(t.Context(), uds.Request{Payload: []byte(`{"action":"refresh","user_id":12}`)})
				}
				if err == nil || strings.Contains(err.Error(), "private-marker") {
					t.Fatalf("unexpected public error: %v", err)
				}
				var herr *uds.HandlerError
				if !errors.As(err, &herr) || (herr.Code == uds.ErrUnauthorized) != tc.dropped {
					t.Fatalf("unexpected classification: %v", err)
				}
				tok, exists, loadErr := svc.loadUserToken(12)
				if loadErr != nil || exists == tc.dropped || (exists && tok.refreshToken != "recoverable") {
					t.Fatalf("stored token existence=%v, expected dropped=%v; error=%v", exists, tc.dropped, loadErr)
				}
			})
		}
	}
}

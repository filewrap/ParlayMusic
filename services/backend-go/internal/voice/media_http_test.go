package voice

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type mediaHTTPFixture func(*http.Request) (*http.Response, error)

func (f mediaHTTPFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMediaRequestDenialsStopAndRedirectsRespectPlayer(t *testing.T) {
	prev := http.DefaultClient
	defer func() { http.DefaultClient = prev }()
	for _, code := range []int{401, 403, 429, 302} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			calls := 0
			http.DefaultClient = &http.Client{Transport: mediaHTTPFixture(func(r *http.Request) (*http.Response, error) {
				calls++
				h := http.Header{}
				if code == 302 {
					h.Set("Location", "https://video.googlevideo.com/fixture")
				}
				return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			})}
			_, err := getMedia(t.Context(), "https://example.invalid/track?do_not_print_this=private", 0)
			if !errors.Is(err, ErrMediaAccessDenied) || strings.Contains(err.Error(), "do_not_print_this") || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

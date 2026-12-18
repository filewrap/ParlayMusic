package voice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
)

// ErrMediaAccessDenied is terminal for a playback attempt, including HTTP
// credentials, quota, or a source requiring its official player. Retrying
// signed URLs or silently substituting other recordings is not appropriate.
var ErrMediaAccessDenied = errors.New("media source declined playback")

func allowedMediaURL(raw string) error {
	if resolver.IsYouTubeMedia(model.Track{StreamURL: raw}) {
		return fmt.Errorf("%w: %w", ErrMediaAccessDenied, resolver.YouTubePlaybackError(raw))
	}
	return nil
}

func getMedia(ctx context.Context, source string, offset int64) (*http.Response, error) {
	if err := allowedMediaURL(source); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, errors.New("invalid media URL")
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	c := *http.DefaultClient
	prior := c.CheckRedirect
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if err := allowedMediaURL(next.URL.String()); err != nil {
			return err
		}
		if len(via) >= 10 {
			return errors.New("too many media redirects")
		}
		if prior != nil {
			return prior(next, via)
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		// Discard the URL wrapper: signed paths and queries are not diagnostics.
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return nil, fmt.Errorf("request media: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case 401, 403, 429:
		return nil, fmt.Errorf("%w (HTTP %d)", ErrMediaAccessDenied, resp.StatusCode)
	}
	return nil, fmt.Errorf("media HTTP %d", resp.StatusCode)
}

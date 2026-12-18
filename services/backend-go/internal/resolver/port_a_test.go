package resolver

import (
	"context"
	"errors"
	"testing"
)

func TestExplicitYouTubeNeverWalksAlternatives(t *testing.T) {
	r := NewRegistry()
	ctx := context.Background()
	for _, q := range []string{"youtube:song", "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "public:song", "https://x.googlevideo.com/videoplayback"} {
		_, err := r.Resolve(ctx, q)
		if !errors.Is(err, ErrYouTubePlayerOnly) {
			t.Errorf("%q: %v", q, err)
		}
	}
}

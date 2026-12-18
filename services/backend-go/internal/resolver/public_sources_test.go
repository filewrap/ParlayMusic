package resolver

import (
	"context"
	"errors"
	"testing"
)

func TestNoYouTubeMirrorTransport(t *testing.T) {
	ctx := context.Background()
	r := NewPublicResolver()
	for _, q := range []string{"public:x", "invidious:x", "piped:x"} {
		if ClassifyQuery(q) != SourcePublic {
			t.Fatalf("wrong source for %s", q)
		}
		if _, err := r.Resolve(ctx, q); !errors.Is(err, ErrYouTubePlayerOnly) {
			t.Fatal(err)
		}
	}
	if _, err := r.Search(ctx, "music", 4); !errors.Is(err, ErrYouTubePlayerOnly) {
		t.Fatal(err)
	}
	if _, err := r.Download(ctx, Track{}, "", nil); !errors.Is(err, ErrYouTubePlayerOnly) {
		t.Fatal(err)
	}
}

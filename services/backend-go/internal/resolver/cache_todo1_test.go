package resolver

import (
	"testing"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
)

// Invalidate must drop the query key too: the next same-query
// play must not hit the dead URL again.
func TestInvalidateDropsQueryKey(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	now := time.Now()
	c := NewCacheWithClock(st, time.Hour, func() time.Time { return now })
	track := model.Track{ID: "abc", Title: "Song", Source: "youtube",
		StreamURL: "https://example.invalid/dead?expire=9999999999"}
	if !c.PutQuery("my song query", track) {
		t.Fatal("PutQuery refused cacheable track")
	}
	if _, hit := c.GetQuery("my song query"); !hit {
		t.Fatal("query cache miss before invalidate")
	}
	c.InvalidateTrack(track)
	if _, hit := c.GetQuery("my song query"); hit {
		t.Fatal("query key survived invalidate: dead URL would be re-hit")
	}
	if _, hit := c.Get(CacheKeyForTrack(track)); hit {
		t.Fatal("track key survived invalidate")
	}
}

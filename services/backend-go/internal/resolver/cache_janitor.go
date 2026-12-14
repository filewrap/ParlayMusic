package resolver

// Cache janitor / cap / negative entries (TODO1-B, deep-audit
// C2/C3): TgMusicBot internal/cache janitor (1m evict sweep) +
// Music163 double-checked cache shape, adapted to the bbolt
// bucket. Expired entries are swept even if never re-read, the
// bucket is capped (oldest first), resolve failures are cached
// briefly so a dead query does not re-run the whole ladder on
// every play, and Invalidate drops every key a track was stored
// under (query keys included — deep-audit C1).

import (
	"context"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
)

// ExpiryMargin is the safety margin before a signed URL's
// expiry at which the cache stops serving it.
const ExpiryMargin = 30 * time.Second

// DefaultCacheMaxEntries caps resolver cache entries.
const DefaultCacheMaxEntries = 2000

// NegativeTTL bounds cached resolve failures. Not-found gets
// the longer TTL; transient/engine failures the shorter.
const (
	NegativeNotFoundTTL  = 5 * time.Minute
	NegativeTransientTTL = 60 * time.Second
)

func (c *Cache) capEntries() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	if v := os.Getenv("PARLAY_CACHE_MAX_ENTRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return DefaultCacheMaxEntries
}

// SetMaxEntries overrides the cap (tests / config).
func (c *Cache) SetMaxEntries(n int) { c.maxEntries = n }

// Prune sweeps expired/corrupt entries and enforces the cap
// (oldest CachedAt first, negative entries evicted before
// positive ones at equal age). Returns entries removed.
func (c *Cache) Prune() int {
	entries, err := c.st.ListCacheEntries()
	if err != nil {
		log.Printf("resolver cache janitor: list failed: %v", err)
		return 0
	}
	now := c.now().Unix()
	var drop []string
	type live struct {
		key string
		e   store.CacheEntry
	}
	var keep []live
	for k, e := range entries {
		if e.ExpiresAt <= now {
			drop = append(drop, k)
			continue
		}
		keep = append(keep, live{k, e})
	}
	if cap := c.capEntries(); len(keep) > cap {
		sort.Slice(keep, func(i, j int) bool {
			if keep[i].e.CachedAt != keep[j].e.CachedAt {
				return keep[i].e.CachedAt < keep[j].e.CachedAt
			}
			if keep[i].e.Negative != keep[j].e.Negative {
				return keep[i].e.Negative
			}
			return keep[i].key < keep[j].key
		})
		for _, l := range keep[:len(keep)-cap] {
			drop = append(drop, l.key)
		}
	}
	if len(drop) > 0 {
		if err := c.st.DeleteCacheEntries(drop); err != nil {
			log.Printf("resolver cache janitor: delete %d failed: %v", len(drop), err)
			return 0
		}
	}
	return len(drop)
}

// StartJanitor runs Prune immediately and then every minute
// until ctx ends (TgMusicBot's 1m janitor cadence).
func (c *Cache) StartJanitor(ctx context.Context) {
	go func() {
		if n := c.Prune(); n > 0 {
			log.Printf("resolver cache janitor: pruned %d entries at startup", n)
		}
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.Prune()
			}
		}
	}()
}

// DeleteTrack drops every entry stored for track — its track
// key AND any query key that resolved to it (C1: the old
// Invalidate left the query key serving the dead URL).
func (c *Cache) DeleteTrack(track model.Track) int {
	entries, err := c.st.ListCacheEntries()
	if err != nil {
		_ = c.Delete(CacheKeyForTrack(track))
		return 1
	}
	var drop []string
	for k, e := range entries {
		if e.Negative {
			continue
		}
		if k == CacheKeyForTrack(track) ||
			(e.Track.ID == track.ID && e.Track.Source == track.Source && track.ID != "") {
			drop = append(drop, k)
		}
	}
	_ = c.st.DeleteCacheEntries(drop)
	return len(drop)
}

// negativeKey is the bucket key for a cached failure.
func negativeKey(query string) string {
	if key, ok := CacheKeyForQuery(query); ok {
		return "neg:" + key
	}
	return "neg:" + QueryKey(query)
}

// GetNegative returns the cached failure text for query, if a
// fresh negative entry exists.
func (c *Cache) GetNegative(query string) (string, bool) {
	e, found, err := c.st.GetCacheEntry(negativeKey(query))
	if err != nil || !found || !e.Negative {
		return "", false
	}
	if e.ExpiresAt <= c.now().Unix() {
		_ = c.st.DeleteCacheEntry(negativeKey(query))
		return "", false
	}
	return e.Error, true
}

// PutNegative caches a resolve failure for ttl.
func (c *Cache) PutNegative(query string, err error, ttl time.Duration) {
	if err == nil || ttl <= 0 {
		return
	}
	now := c.now()
	_ = c.st.PutCacheEntry(negativeKey(query), store.CacheEntry{
		Negative:  true,
		Error:     err.Error(),
		ExpiresAt: now.Add(ttl).Unix(),
		CachedAt:  now.Unix(),
	})
}

// ClearNegative drops a cached failure (a success supersedes it).
func (c *Cache) ClearNegative(query string) {
	_ = c.st.DeleteCacheEntry(negativeKey(query))
}

// negativeTTLFor picks the negative TTL for a resolve error:
// catalogue misses cache longer than outages/credentials.
// Credential errors are never negative-cached (adding a key
// must take effect immediately) — ttl 0.
func negativeTTLFor(err error) time.Duration {
	if err == nil || IsMissingCredential(err) {
		return 0
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"no results", "not found", "no playable", "has no lyrics", "no track", "empty"} {
		if strings.Contains(msg, s) {
			return NegativeNotFoundTTL
		}
	}
	return NegativeTransientTTL
}

package voice

// Audio file-cache hardening (TODO1-B, deep-audit C4): the key
// used to be host+path only, so quality/signed variants of one
// track collided; persists raced on a shared dst.tmp; warms
// duplicated unboundedly; nothing capped or expired the dir.
// Now: quality-significant query params join the key (signature
// params do not), persists write a unique tmp + atomic rename,
// hits are integrity-checked (size + media first byte, corrupt
// entries deleted), warms are singleflight per key, and a
// throttled prune enforces age + total-size caps.

import (
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// qualityParams are query keys that select a different encode
// of the same track; everything else (expire/signature/ip/...)
// is per-request signing noise.
var qualityParams = []string{
	"itag", "quality", "format", "br", "bitrate", "codec",
	"mime", "rate", "level", "type",
}

func audioCacheKeyMaterial(u *url.URL) string {
	var parts []string
	q := u.Query()
	for _, k := range qualityParams {
		if v := q.Get(k); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	sort.Strings(parts)
	return u.Host + u.Path + "?" + strings.Join(parts, "&")
}

var (
	warmMu    sync.Mutex
	warming   = map[string]bool{}
	pruneMu   sync.Mutex
	lastPrune time.Time
)

// claimWarm singleflights WarmAudioCache per cache path.
func claimWarm(path string) bool {
	warmMu.Lock()
	defer warmMu.Unlock()
	if warming[path] {
		return false
	}
	warming[path] = true
	return true
}

func releaseWarm(path string) {
	warmMu.Lock()
	defer warmMu.Unlock()
	delete(warming, path)
}

// audioCacheValid integrity-checks a cached file: non-trivial
// size and a media first byte (not a JSON/HTML error doc).
func audioCacheValid(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.Size() < 1024 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [1]byte
	if _, err := f.Read(b[:]); err != nil {
		return false
	}
	return validateMediaFirstByte(b[0], path) == nil
}

func audioCacheMaxBytes() int64 {
	if v := os.Getenv("PARLAY_AUDIO_CACHE_MAX_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 2 << 30 // 2 GiB
}

func audioCacheMaxAge() time.Duration {
	if v := os.Getenv("PARLAY_AUDIO_CACHE_MAX_AGE_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Hour
		}
	}
	return 7 * 24 * time.Hour
}

// pruneAudioCache deletes entries past max age, then oldest
// first until under the size cap. Throttled to once an hour
// unless force. Returns files removed.
func pruneAudioCache(force bool) int {
	pruneMu.Lock()
	if !force && time.Since(lastPrune) < time.Hour {
		pruneMu.Unlock()
		return 0
	}
	lastPrune = time.Now()
	pruneMu.Unlock()
	dir := audioCacheDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	type ent struct {
		path string
		size int64
		mod  time.Time
	}
	var live []ent
	var total int64
	removed := 0
	cutoff := time.Now().Add(-audioCacheMaxAge())
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if strings.HasSuffix(e.Name(), ".tmp") && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(path)
			removed++
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
			removed++
			continue
		}
		live = append(live, ent{path, info.Size(), info.ModTime()})
		total += info.Size()
	}
	if max := audioCacheMaxBytes(); total > max {
		sort.Slice(live, func(i, j int) bool { return live[i].mod.Before(live[j].mod) })
		for _, l := range live {
			if total <= max {
				break
			}
			if os.Remove(l.path) == nil {
				total -= l.size
				removed++
			}
		}
	}
	if removed > 0 {
		log.Printf("cache janitor: audio cache pruned %d files", removed)
	}
	return removed
}

// Idle-download cleanup (unification step 7, TgMusicBot
// disk/cleanup.go idea re-implemented): files in the downloads
// directory that nothing references any more are deleted once
// they have been idle past a threshold (default 2 h, TgMusicBot's
// value; PARLAY_DOWNLOAD_IDLE_HOURS, 0 disables the periodic run).
//
// Parlay adaptation: a completed download is a library-cache file,
// not a throwaway playback file, so library-indexed files are
// NEVER deleted here (library.delete / cache.clear own those).
// What this reclaims is the orphan set: partials from crashed
// runs, files whose index entry was cleared, pre-index leftovers.
// Live runs' files and anything younger than the threshold are
// protected. The same sweep backs the sudo /cleanup command
// (download.cleanup IPC, Navidrome-bot /cleanup idea) with a
// dry-run mode.
package download

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/uds"
)

// DefaultIdleHours is TgMusicBot's unused-file threshold.
const DefaultIdleHours = 2

// CleanupResult is the download.cleanup response shape.
type CleanupResult struct {
	Removed   int   `json:"removed"`
	Bytes     int64 `json:"bytes"`
	Kept      int   `json:"kept"`
	DryRun    bool  `json:"dry_run"`
	IdleHours int   `json:"idle_hours"`
}

// idleHours reads PARLAY_DOWNLOAD_IDLE_HOURS (default 2; 0 or
// negative disables the periodic sweep).
func idleHours() int {
	if v := os.Getenv("PARLAY_DOWNLOAD_IDLE_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return DefaultIdleHours
}

// liveFilePaths returns the file paths live runs have recorded.
func (r *Registry) liveFilePaths() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for _, run := range r.live {
		if p := run.FilePath(); p != "" {
			out[p] = true
		}
	}
	return out
}

// cleanupIdle sweeps dir once. protected(path) reports files that
// must survive regardless of age (library-indexed, live runs).
func cleanupIdle(dir string, maxAge time.Duration, dryRun bool, protected func(string) bool, now time.Time) CleanupResult {
	res := CleanupResult{DryRun: dryRun, IdleHours: int(maxAge / time.Hour)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res // missing dir = nothing to clean, not an error
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if now.Sub(info.ModTime()) < maxAge || (protected != nil && protected(path)) {
			res.Kept++
			continue
		}
		if !dryRun {
			if err := os.Remove(path); err != nil {
				res.Kept++
				continue
			}
		}
		res.Removed++
		res.Bytes += info.Size()
	}
	return res
}

// sweep runs one cleanup over the service download dir.
func (s *Service) sweep(dryRun bool) CleanupResult {
	hours := idleHours()
	if hours <= 0 {
		hours = DefaultIdleHours // manual /cleanup still works when periodic is off
	}
	live := s.registry.liveFilePaths()
	index := library.SharedIndex()
	protected := func(path string) bool {
		if live[path] {
			return true
		}
		_, ok := index.GetByPath(path)
		return ok
	}
	return cleanupIdle(s.destDir(), time.Duration(hours)*time.Hour, dryRun, protected, time.Now())
}

// handleCleanup implements download.cleanup: {dry_run?} ->
// CleanupResult. Sudo gating is the core's (/cleanup is sudo-only).
func (s *Service) handleCleanup(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		DryRun bool `json:"dry_run"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, "bad download.cleanup request: "+err.Error())
		}
	}
	return s.sweep(body.DryRun), nil
}

// StartIdleCleanup runs the sweep hourly until ctx ends. A
// threshold of 0 (PARLAY_DOWNLOAD_IDLE_HOURS=0) disables it.
func (s *Service) StartIdleCleanup(ctx context.Context) {
	if idleHours() <= 0 {
		log.Printf("download: idle cleanup disabled (PARLAY_DOWNLOAD_IDLE_HOURS=0)")
		return
	}
	go func() {
		// First sweep shortly after boot (crash orphans), then hourly.
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if res := s.sweep(false); res.Removed > 0 {
					log.Printf("download: idle cleanup removed %d files (%d bytes), kept %d",
						res.Removed, res.Bytes, res.Kept)
				}
				timer.Reset(time.Hour)
			}
		}
	}()
}

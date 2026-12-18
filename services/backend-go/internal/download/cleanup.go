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
// Live runs' files, playing/queued tracks' files (the room
// holds, TgMusicBot disk.SetPlaying/Hold shape), library-indexed
// files, and anything younger than the threshold are protected.
// The sweep is recursive (album/playlist subdirectories) and
// refuses a downloads dir that contains the application working
// directory (TgMusicBot sweep guard). The same sweep backs the
// sudo /cleanup command
// (download.cleanup IPC, Navidrome-bot /cleanup idea) with a
// dry-run mode.
package download

import (
	"context"
	"encoding/json"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
	// Audioless mode (port group C item 17, music-bot /cleanup):
	// release folders left with only sidecars after their audio was
	// deleted/moved. DirsRemoved counts folders, Removed/Bytes the
	// sidecar files inside them.
	Mode        string   `json:"mode,omitempty"`
	DirsRemoved int      `json:"dirs_removed,omitempty"`
	Dirs        []string `json:"dirs,omitempty"`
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

// normalizePath canonicalises a path for hold comparison:
// absolute, symlinks resolved when the file exists (TgMusicBot
// localPath). A URL or empty path normalises to "".
func normalizePath(path string) string {
	if path == "" || strings.Contains(path, "://") {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// cleanupIdle sweeps dir once, recursively. protected(path)
// reports files that must survive regardless of age
// (library-indexed, live runs, playing/queued holds); it
// receives the normalised absolute path.
func cleanupIdle(dir string, maxAge time.Duration, dryRun bool, protected func(string) bool, now time.Time) CleanupResult {
	res := CleanupResult{DryRun: dryRun, IdleHours: int(maxAge / time.Hour)}
	root := normalizePath(dir)
	if root == "" {
		return res // missing dir = nothing to clean, not an error
	}
	_ = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() && path == filepath.Join(root, ".jobs") { return filepath.SkipDir }
		if err != nil || e.IsDir() || !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil
		}
		if now.Sub(info.ModTime()) < maxAge || (protected != nil && protected(path)) {
			res.Kept++
			return nil
		}
		if !dryRun {
			if err := os.Remove(path); err != nil {
				res.Kept++
				return nil
			}
		}
		res.Removed++
		res.Bytes += info.Size()
		return nil
	})
	return res
}

// heldFilePaths returns the normalised file paths that must
// survive a sweep: live download runs' files plus every
// playing/queued track's file (its local stream path when it
// has one, and its library-indexed download). This is the
// TgMusicBot playing/pending hold set, derived from room state
// instead of a parallel registry that can drift.
func (s *Service) heldFilePaths() map[string]bool {
	out := map[string]bool{}
	for p := range s.registry.liveFilePaths() {
		if n := normalizePath(p); n != "" {
			out[n] = true
		}
	}
	if s.deps == nil || s.deps.Room == nil {
		return out
	}
	index := library.SharedIndex()
	for _, track := range s.deps.Room.HeldTracks() {
		if n := normalizePath(track.StreamURL); n != "" {
			out[n] = true
		}
		if entry, ok := index.Get(track.ID); ok {
			if n := normalizePath(entry.FilePath); n != "" {
				out[n] = true
			}
		}
	}
	return out
}

// sweep runs one cleanup over the service download dir.
func (s *Service) sweep(dryRun bool) CleanupResult {
	hours := idleHours()
	if hours <= 0 {
		hours = DefaultIdleHours // manual /cleanup still works when periodic is off
	}
	dir := s.destDir()
	// TgMusicBot guard: never sweep a downloads dir that
	// contains the application working directory — a
	// misconfigured data dir must not eat the app.
	if root := normalizePath(dir); root != "" {
		if wd, err := os.Getwd(); err == nil {
			if rel, err := filepath.Rel(root, wd); err == nil &&
				(rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
				log.Printf("download: idle cleanup refused: downloads dir %s contains the working directory", root)
				return CleanupResult{DryRun: dryRun, IdleHours: hours}
			}
		}
	}
	held := s.heldFilePaths()
	index := library.SharedIndex()
	protected := func(path string) bool {
		if held[path] {
			return true
		}
		_, ok := index.GetByPath(path)
		return ok
	}
	return cleanupIdle(dir, time.Duration(hours)*time.Hour, dryRun, protected, time.Now())
}

var audioExts = map[string]bool{
	".flac": true, ".mp3": true, ".m4a": true, ".ogg": true,
	".opus": true, ".wav": true, ".aiff": true, ".alac": true,
	".ape": true, ".wv": true, ".aac": true, ".wma": true,
}

// cleanupAudioless removes release folders under root that contain
// no audio file anywhere beneath them (sidecars only: cover art,
// .nfo/.cue/.log/.lrc/.txt). The root itself is never removed; a
// folder holding a live run's file is protected; empty parent
// (artist) folders left behind are removed too. Deepest-first so a
// nested audioless tree collapses in one pass. Dry-run reports the
// same numbers without touching disk.
func cleanupAudioless(root string, dryRun bool, protected func(string) bool) CleanupResult {
	res := CleanupResult{DryRun: dryRun, Mode: "audioless", Dirs: []string{}}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return res
	}
	// Collect every directory (except root) with its file stats.
	type dirInfo struct {
		files int
		bytes int64
		audio bool
	}
	dirs := map[string]*dirInfo{}
	var order []string
	_ = filepath.WalkDir(rootAbs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == filepath.Join(rootAbs, ".jobs") { return filepath.SkipDir }
			if path != rootAbs {
				dirs[path] = &dirInfo{}
				order = append(order, path)
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		isAudio := audioExts[strings.ToLower(filepath.Ext(path))]
		// Credit every ancestor below root.
		for dir := filepath.Dir(path); dir != rootAbs && strings.HasPrefix(dir, rootAbs); dir = filepath.Dir(dir) {
			di := dirs[dir]
			if di == nil {
				break
			}
			di.files++
			di.bytes += info.Size()
			if isAudio {
				di.audio = true
			}
		}
		return nil
	})
	// Deepest first.
	sort.Slice(order, func(i, j int) bool {
		return strings.Count(order[i], string(os.PathSeparator)) >
			strings.Count(order[j], string(os.PathSeparator))
	})
	removed := map[string]bool{}
	for _, dir := range order {
		di := dirs[dir]
		if di.audio {
			res.Kept++
			continue
		}
		if protected != nil && protected(dir) {
			res.Kept++
			continue
		}
		// A parent whose only content was an already-removed child
		// counts as a removed dir with no extra files.
		rel, rerr := filepath.Rel(rootAbs, dir)
		if rerr != nil {
			rel = dir
		}
		if !dryRun {
			if err := os.RemoveAll(dir); err != nil {
				res.Kept++
				continue
			}
		}
		removed[dir] = true
		res.DirsRemoved++
		res.Dirs = append(res.Dirs, rel)
		// Files were credited to ancestors too; count each file
		// once by only adding the deepest removed dir's own total
		// when no removed descendant already accounted for it.
		hasRemovedChild := false
		for other := range removed {
			if other != dir && strings.HasPrefix(other, dir+string(os.PathSeparator)) {
				hasRemovedChild = true
				break
			}
		}
		if !hasRemovedChild {
			res.Removed += di.files
			res.Bytes += di.bytes
		}
	}
	sort.Strings(res.Dirs)
	return res
}

// sweepAudioless runs the audioless pass over the download dir,
// protecting folders a live run is writing into.
func (s *Service) sweepAudioless(dryRun bool) CleanupResult {
	live := s.registry.liveFilePaths()
	protected := func(dir string) bool {
		for p := range live {
			if p == dir || strings.HasPrefix(p, dir+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}
	return cleanupAudioless(s.destDir(), dryRun, protected)
}

// handleCleanup implements download.cleanup: {dry_run?, mode?} ->
// CleanupResult. mode=audioless selects the release-folder pass;
// anything else is the idle-orphan sweep. Sudo gating is the
// core's (/cleanup is sudo-only).
func (s *Service) handleCleanup(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		DryRun bool   `json:"dry_run"`
		Mode   string `json:"mode"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, "bad download.cleanup request: "+err.Error())
		}
	}
	if body.Mode == "audioless" {
		return s.sweepAudioless(body.DryRun), nil
	}
	if body.Mode != "" && body.Mode != "idle" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "unknown cleanup mode "+body.Mode+" (want idle|audioless)")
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

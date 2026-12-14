// Download handlers: download.youtube / .deezer / .tiktok /
// .navidrome / .spotify / .spotify_playlist / .soulseek, plus
// download.progress / download.cancel, download.prefs, mix.generate.
// vc.play_file is NOT owned here: it is the handlers record-only
// version per inventory §3.3 (the download package's feed-binding
// duplicate was deleted in the Wave 2 verification pass).
//
// Shared shape (§2): every download.* POST opens a progress run
// before the provider runs; the run_id rides back in the response.
// The core passes a 120 s call-site budget for these POSTs
// (uds-protocol §4 note; parlay.toml [timeouts] download_ms replaces
// it in the config rewrite). Files over MaxBotAPIBYTES are reported
// oversize:true and NOT failed. Partial files are deleted on failure.
package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

// Service holds the download handlers' dependencies.
type Service struct {
	deps     *app.Deps
	registry *Registry
	prefs    *PrefsStore

	// downloadOne performs one provider download for a resolved
	// track. It defaults to deps.Registry.Download; tests replace it
	// with a local fake so handler logic is testable without the
	// network, the daemon, or any provider. Production always uses
	// the registry (never a second download loop).
	downloadOne func(ctx context.Context, track model.Track, destDir string, onProgress resolver.ProgressFunc) (resolver.DownloadResult, error)
}

// NewService builds a Service over deps, using the process-wide run
// registry and prefs store.
func NewService(deps *app.Deps) *Service {
	s := &Service{
		deps:     deps,
		registry: SharedRegistry(),
		prefs:    SharedPrefs(),
	}
	if deps != nil && deps.Registry != nil {
		s.downloadOne = deps.Registry.Download
	} else {
		s.downloadOne = func(context.Context, model.Track, string, resolver.ProgressFunc) (resolver.DownloadResult, error) {
			return resolver.DownloadResult{}, uds.NewHandlerError(uds.ErrEngineUnavailable, "resolver registry is not configured")
		}
	}
	return s
}

// NewServiceWithRegistry builds a Service with explicit registry /
// prefs (tests).
func NewServiceWithRegistry(deps *app.Deps, registry *Registry, prefs *PrefsStore) *Service {
	s := NewService(deps)
	s.registry = registry
	s.prefs = prefs
	return s
}

// Register registers every download-owned action on the UDS server:
// download.youtube, download.deezer, download.tiktok,
// download.navidrome, download.spotify, download.spotify_playlist,
// download.soulseek, download.progress, download.cancel,
// download.cancel_chat, download.prefs, mix.generate. (vc.play_file is registered by
// handlers only — see the package header.)
func Register(s *uds.Server, d *app.Deps) {
	svc := NewService(d)
	s.Register("download.youtube", svc.handleYouTube)
	s.Register("download.deezer", svc.handleDeezer)
	s.Register("download.tiktok", svc.handleTikTok)
	s.Register("download.navidrome", svc.handleNavidrome)
	s.Register("download.spotify", svc.handleSpotify)
	s.Register("download.spotify_playlist", svc.handleSpotifyPlaylist)
	s.Register("download.soulseek", svc.handleSoulseek)
	s.Register("download.progress", svc.handleProgress)
	s.Register("download.cancel", svc.handleCancel)
	s.Register("download.cancel_chat", svc.handleCancelChat)
	s.Register("download.prefs", svc.handlePrefs)
	s.Register("download.cleanup", svc.handleCleanup)
	svc.StartIdleCleanup(context.Background())
	s.Register("mix.generate", svc.handleMix)
}

// --- shared job plumbing --------------------------------------------

// downloadRequest is the common download.* POST body.
type downloadRequest struct {
	Query       string `json:"query"`
	URL         string `json:"url"`
	RequestedBy int64  `json:"requested_by"`
	Async       bool   `json:"async"`
	// ClientRunID is the core-minted run id on its Cancel button
	// (pl:dl:cancel:<run_id>). Recording it on the run lets the
	// core cancel THIS run via download.cancel mid-download,
	// instead of the per-chat blast (download.cancel_chat) that
	// also kills unrelated downloads in the same chat — the
	// Yukki download.go cancel shape, per-session (port group A
	// item 5).
	ClientRunID string `json:"client_run_id"`
	ChatID      int64  `json:"chat_id"`
	// Collection download-all (port group C item 19): kind+id
	// (album|playlist|artist) or a Deezer collection URL in query;
	// mode zip|files, same delivery shape as download.spotify_playlist.
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Mode string `json:"mode"`
}

// decodeDownloadRequest decodes a download.* body.
func decodeDownloadRequest(req uds.Request) (downloadRequest, error) {
	var body downloadRequest
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return body, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad download request: %v", err))
		}
	}
	return body, nil
}

// destDir returns the download destination: <data_dir>/downloads.
func (s *Service) destDir() string {
	if s.deps != nil && s.deps.Config != nil {
		return filepath.Join(s.deps.Config.Backend.DataDir, "downloads")
	}
	return resolver.DefaultDownloadDir()
}

// mapDownloadErr maps a provider error onto a contract error code:
// missing credential / upstream unavailable -> engine_unavailable,
// everything else from a download provider -> download_failed (never
// a fake success, never a bare internal). Validation errors are
// raised as bad_request before the provider runs and never reach here.
func mapDownloadErr(err error) error {
	if err == nil {
		return nil
	}
	var herr *uds.HandlerError
	if errors.As(err, &herr) {
		return herr
	}
	if resolver.IsMissingCredential(err) {
		return uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
	}
	var unavail *resolver.EngineUnavailable
	if errors.As(err, &unavail) {
		// Soulseek distinguishes the two in the contract (§2.7):
		// "found nothing usable" means the search ran — that is a
		// download_failed, not an unavailable engine.
		if strings.Contains(err.Error(), "found nothing usable") {
			return uds.NewHandlerError(uds.ErrDownloadFailed, err.Error())
		}
		return uds.NewHandlerError(uds.ErrEngineUnavailable, err.Error())
	}
	if isCancelErr(err) {
		return uds.NewHandlerError(uds.ErrDownloadFailed, "cancelled by user")
	}
	return uds.NewHandlerError(uds.ErrDownloadFailed, err.Error())
}

// runJob runs one download job under the registry. do performs the
// provider work and returns the response data object (without
// run_id — runJob adds it). On error the run fails with the humanised
// reason, partial files are deleted, and the error is mapped onto a
// contract code. When async is set (E1) the job runs in the
// background and runJob returns {run_id, phase: "searching"}
// immediately; on async success a DownloadReady event fires.
func (s *Service) runJob(ctx context.Context, req uds.Request, kind, title string, async bool, do func(ctx context.Context, run *Run, dest string) (map[string]any, error)) (any, error) {
	dest := s.destDir()
	// The core's client_run_id / chat_id ride in the same body the
	// handler decoded; re-decode here so every runJob caller gets
	// the cancel alias without a signature change per handler.
	body, _ := decodeDownloadRequest(req)
	chatID := req.ChatID
	if chatID == 0 {
		chatID = body.ChatID
	}
	if async {
		// Detached from the request context (the core has already
		// had its answer); the run's own cancel still works via
		// download.cancel.
		run := s.registry.NewRun(context.Background(), kind, title)
		if chatID != 0 {
			run.SetChatID(chatID)
		}
		s.registry.SetClientID(run, body.ClientRunID)
		go s.executeJob(req, run, dest, true, do)
		return map[string]any{"run_id": run.ID, "phase": string(PhaseSearching)}, nil
	}
	run := s.registry.NewRun(ctx, kind, title)
	if chatID != 0 {
		run.SetChatID(chatID)
	}
	s.registry.SetClientID(run, body.ClientRunID)
	return s.executeJob(req, run, dest, false, do)
}

func (s *Service) executeJob(req uds.Request, run *Run, dest string, async bool, do func(ctx context.Context, run *Run, dest string) (map[string]any, error)) (any, error) {
	// Per-job staging dir inside dest: failure cleanup removes
	// ONLY this job's files. The old snapshot-diff of the shared
	// dest deleted every new file, including a concurrent job's
	// finished downloads (deep audit B D1).
	staging := filepath.Join(dest, ".job-"+run.ID)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		run.Fail(s.registry, humanizeFailure(err))
		return nil, mapDownloadErr(err)
	}
	// The job runs on the run's own context: for a synchronous run
	// that derives from the request context (deadline/cancel
	// propagate); for an async run it is the detached context the
	// registry cancels. Providers check it between chunks/tracks.
	data, err := do(run.Context(), run, staging)
	if err != nil {
		_ = os.RemoveAll(staging)
		run.Fail(s.registry, humanizeFailure(err))
		return nil, mapDownloadErr(err)
	}
	if data != nil {
		data = promoteStaged(data, staging, dest).(map[string]any)
	}
	_ = os.RemoveAll(staging)
	run.Finish(s.registry)
	if data == nil {
		data = map[string]any{}
	}
	data["run_id"] = run.ID
	// Async completion: the core learns via download.progress, and
	// via the DownloadReady event (§4.5 — async downloads only;
	// synchronous POSTs must NOT fire it, the response already
	// carries the result).
	if async {
		chatID := int64(0)
		if req.HasChatID {
			chatID = req.ChatID
		}
		if s.deps != nil && s.deps.Server != nil {
			filePath, _ := data["file_path"].(string)
			s.deps.Server.Emit("DownloadReady", chatID, map[string]any{
				"run_id": run.ID, "file_path": filePath,
				"track": data["track"], "chat_id": chatID,
			})
		}
	}
	return data, nil
}

// promoteStaged moves every file the job produced from its
// staging dir into dest (preserving relative paths, never
// overwriting: a name clash gets a unique suffix), re-points
// the library index, and rewrites staged paths in the result
// data to their promoted paths.
func promoteStaged(data any, staging, dest string) any {
	moved := map[string]string{}
	_ = filepath.WalkDir(staging, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(staging, path)
		if rerr != nil {
			return nil
		}
		target := filepath.Join(dest, rel)
		if _, serr := os.Stat(target); serr == nil {
			ext := filepath.Ext(target)
			base := strings.TrimSuffix(target, ext)
			for i := 1; ; i++ {
				cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
				if _, serr := os.Stat(cand); os.IsNotExist(serr) {
					target = cand
					break
				}
			}
		}
		if merr := os.MkdirAll(filepath.Dir(target), 0o755); merr != nil {
			return nil
		}
		if rerr := os.Rename(path, target); rerr != nil {
			return nil
		}
		moved[path] = target
		library.SharedIndex().MovePath(path, target)
		return nil
	})
	var rewrite func(v any) any
	rewrite = func(v any) any {
		switch t := v.(type) {
		case string:
			if to, ok := moved[t]; ok {
				return to
			}
			if strings.HasPrefix(t, staging+string(filepath.Separator)) {
				if to, ok := moved[t]; ok {
					return to
				}
				rel, _ := filepath.Rel(staging, t)
				return filepath.Join(dest, rel)
			}
			return t
		case map[string]any:
			for k, val := range t {
				t[k] = rewrite(val)
			}
			return t
		case []any:
			for i, val := range t {
				t[i] = rewrite(val)
			}
			return t
		case []string:
			for i, val := range t {
				t[i] = rewrite(val).(string)
			}
			return t
		default:
			return v
		}
	}
	return rewrite(data)
}

// finishFile applies the download prefs to a finished file and
// records it in the library index: the path_template rename (single
// files only — album/playlist outputs keep their names), the
// oversize flag, and the library record (so search results and
// now-playing can carry size_bytes, §9-E10/E11). It returns the final
// path, size and oversize flag.
func (s *Service) finishFile(userID int64, res resolver.DownloadResult, rename bool) (string, int64, bool, error) {
	path := res.FilePath
	// Tag/repair the finished file (audit 2026-12-13 items
	// 31/32): MP3s get ID3 title/artist/cover, OGGs get page
	// serial/CRC repair. Best effort — a tagging failure never
	// fails a download that already produced the file.
	size := res.SizeBytes
	if path != "" {
		var before int64
		if st, err := os.Stat(path); err == nil {
			before = st.Size()
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".mp3":
			_ = tagMP3File(context.Background(), path, res.Track)
		case ".ogg":
			_ = repairOGGFile(path)
		}
		// Apply only the tagging/repair byte delta: the
		// reported SizeBytes stays authoritative for the
		// oversize call.
		if st, err := os.Stat(path); err == nil && size > 0 {
			size += st.Size() - before
		}
	}
	if size == 0 {
		if st, err := os.Stat(path); err == nil {
			size = st.Size()
		}
	}
	oversize := size > MaxBotAPIBYTES
	if rename && path != "" {
		prefs := s.prefs.Get(userID)
		ext := strings.TrimPrefix(filepath.Ext(path), ".")
		if ext == "" {
			ext = "mp3"
		}
		target := applyTemplate(prefs.PathTemplate, templateTrack{
			artistName: res.Track.Artist, titleName: res.Track.Title, idName: res.Track.ID,
		}, ext)
		dir := filepath.Dir(path)
		dst := filepath.Join(dir, target)
		if dst != path {
			if _, err := os.Stat(dst); err == nil {
				// Collision: disambiguate with the track id.
				base := strings.TrimSuffix(target, "."+ext)
				dst = filepath.Join(dir, resolver.SanitizeFilename(base+" ["+res.Track.ID+"]")+"."+ext)
			}
			if err := os.Rename(path, dst); err == nil {
				path = dst
			}
			// A failed rename keeps the original path — the file
			// still exists and the download still succeeded.
		}
	}
	if path != "" {
		library.SharedIndex().Record(res.Track, path, size)
	}
	return path, size, oversize, nil
}

// fileResult renders the standard single-file download response.
func fileResult(path string, track model.Track, size int64, oversize bool) map[string]any {
	track.SizeBytes = size
	return map[string]any{
		"file_path":  path,
		"oversize":   oversize,
		"size_bytes": size,
		"track":      track,
	}
}

// checkDaemonFormat enforces the download.prefs format on
// daemon-backed downloads: the yt-dlp daemon extracts mp3 only
// (scripts/yt_dlp_worker.py hardcodes preferredcodec mp3). A
// non-mp3 format is refused honestly instead of silently delivering
// an mp3 the user did not ask for. The fix is a format parameter on
// the daemon download method (resolver/yt-dlp + worker change).
func checkDaemonFormat(prefs Prefs) error {
	if prefs.Format != "" && prefs.Format != "mp3" {
		return uds.NewHandlerError(uds.ErrEngineUnavailable,
			fmt.Sprintf("download format %q is not available: the yt-dlp daemon extracts mp3 only; set format to mp3 in download.prefs", prefs.Format))
	}
	return nil
}

// resolveTrack resolves a query to a track through the registry, or
// an honest engine_unavailable when the registry is absent.
func (s *Service) resolveTrack(ctx context.Context, query string) (model.Track, error) {
	if s.deps == nil || s.deps.Registry == nil {
		return model.Track{}, uds.NewHandlerError(uds.ErrEngineUnavailable, "resolver registry is not configured")
	}
	track, err := s.deps.Registry.Resolve(ctx, query)
	if err != nil {
		return model.Track{}, mapDownloadErr(err)
	}
	return track, nil
}

// downloadTrack downloads a resolved track through the registry (or
// the test seam) with progress into the run.
func (s *Service) downloadTrack(ctx context.Context, run *Run, track model.Track, destDir string) (resolver.DownloadResult, error) {
	return s.downloadOne(ctx, track, destDir, run.ProgressFunc())
}

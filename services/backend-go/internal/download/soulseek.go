package download

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

// soulseekRequest is the download.soulseek body (§2.7).
type soulseekRequest struct {
	Query       string `json:"query"`
	Artist      string `json:"artist"`
	Title       string `json:"title"`
	DurationSec int    `json:"duration_sec"`
	AcceptLossy bool   `json:"accept_lossy"`
	Album       *struct {
		Artist string `json:"artist"`
		Title  string `json:"title"`
		Tracks []struct {
			Title       string `json:"title"`
			Artist      string `json:"artist"`
			DurationSec int    `json:"duration_sec"`
		} `json:"tracks"`
	} `json:"album"`
	RequestedBy int64 `json:"requested_by"`
	Async       bool  `json:"async"`
}

// handleSoulseek implements download.soulseek (§2.7): single-track
// and album downloads via slskd. slskd down -> engine_unavailable
// naming SLSKD_URL; search ran but nothing usable ->
// download_failed with the ladder diagnosis (only-lossy /
// no-match / nothing).
//
// Lossy gate (TODO1 group C, deepE E6): accept_lossy=false is
// lossless-only; a miss with an acceptable lossy copy (mp3
// >= 256 kbps / m4a) fails with lossy_available + summary on the
// run snapshot for the core opt-in prompt. accept_lossy=true
// re-issues through the gate and downloads the lossy copy.
// Album downloads run the folder phase (coverage >= 0.75 peer
// folder whole, quality-locked gap-fill from the album pool).
func (s *Service) handleSoulseek(ctx context.Context, req uds.Request) (any, error) {
	var body soulseekRequest
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad download.soulseek request: %v", err))
		}
	}
	if body.Album != nil {
		return s.handleSoulseekAlbum(ctx, req, body)
	}
	query := strings.TrimSpace(body.Query)
	artist := strings.TrimSpace(body.Artist)
	title := strings.TrimSpace(body.Title)
	if query == "" && title == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "query (or artist + title) is required")
	}
	if query == "" {
		query = strings.TrimSpace(artist + " - " + title)
	}
	if artist == "" || title == "" {
		// Split "Artist - Title" the way the resolver does.
		a, t := splitArtistTitle(query)
		if artist == "" {
			artist = a
		}
		if title == "" {
			title = t
		}
	}
	track := model.Track{Artist: artist, Title: title, Source: string(resolver.SourceSoulseek), DurationSec: int64(body.DurationSec)}
	return s.runJob(ctx, req, "download.soulseek", query, body.Async, func(ctx context.Context, run *Run) (map[string]any, error) {
		res, err := s.soulseekDownload(ctx, run, track, s.destDirFor(ctx), body.AcceptLossy)
		if err != nil {
			return nil, err
		}
		path, size, oversize, err := s.finishFile(body.RequestedBy, res, true)
		if err != nil {
			return nil, err
		}
		data := fileResult(path, res.Track, size, oversize)
		data["peer"] = res.Peer
		data["format"] = res.Format
		if data["format"] == "" {
			data["format"] = "flac"
		}
		data["source"] = "soulseek"
		return data, nil
	})
}

// soulseekDownload runs one Soulseek track through the ladder +
// lossy gate (resolver DownloadWithOptions). The test seam
// (downloadOne) is used only when no registry is wired.
func (s *Service) soulseekDownload(ctx context.Context, run *Run, track model.Track, dest string, acceptLossy bool) (resolver.DownloadResult, error) {
	if s.deps != nil && s.deps.Registry != nil && s.deps.Registry.Soulseek() != nil {
		return s.deps.Registry.Soulseek().DownloadWithOptions(ctx, track, dest,
			resolver.SoulseekOptions{AcceptLossy: acceptLossy}, run.ProgressFunc())
	}
	return s.downloadTrack(ctx, run, track, dest)
}

// handleSoulseekAlbum downloads an album via the folder phase
// with per-track gap-fill (§2.7 + deepE E5). Per-track checklist
// in the run; failed lists [title, reason] per miss; zero
// downloads -> download_failed naming the first failure.
func (s *Service) handleSoulseekAlbum(ctx context.Context, req uds.Request, body soulseekRequest) (any, error) {
	album := body.Album
	if len(album.Tracks) == 0 {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "album.tracks is required")
	}
	albumTitle := strings.TrimSpace(album.Title)
	if albumTitle == "" {
		albumTitle = "album"
	}
	albumArtist := strings.TrimSpace(album.Artist)
	return s.runJob(ctx, req, "download.soulseek", albumTitle, body.Async, func(ctx context.Context, run *Run) (map[string]any, error) {
		tracks := make([]model.Track, len(album.Tracks))
		titles := make([]string, len(album.Tracks))
		for i, t := range album.Tracks {
			artist := strings.TrimSpace(t.Artist)
			if artist == "" {
				artist = albumArtist
			}
			tracks[i] = model.Track{Artist: artist, Title: strings.TrimSpace(t.Title),
				Album: albumTitle, Source: string(resolver.SourceSoulseek),
				DurationSec: int64(t.DurationSec)}
			titles[i] = strings.TrimSpace(artist + " - " + t.Title)
		}
		run.SetTitles(titles)
		albumDir := filepath.Join(s.destDirFor(ctx), resolver.SanitizeFilename(strings.TrimSpace(albumArtist+" - "+albumTitle)))
		if err := ensureDir(albumDir); err != nil {
			return nil, uds.NewHandlerError(uds.ErrDownloadFailed, fmt.Sprintf("cannot create album dir: %v", err))
		}
		var results []resolver.AlbumTrackResult
		if s.deps != nil && s.deps.Registry != nil && s.deps.Registry.Soulseek() != nil {
			var err error
			results, err = s.deps.Registry.Soulseek().DownloadAlbum(ctx, albumArtist, albumTitle,
				tracks, albumDir, resolver.SoulseekOptions{AcceptLossy: body.AcceptLossy},
				run.ProgressFunc(),
				func(title, state string, peer, reason *string) {
					run.SetTrack(title, state, map[string]float64{"done": 100}[state], peer, reason)
				})
			if err != nil && len(results) == 0 {
				return nil, err
			}
		} else {
			// No registry (tests): per-track seam fallback.
			for i, track := range tracks {
				run.SetTrack(titles[i], "downloading", 0, nil, nil)
				res, err := s.downloadTrack(ctx, run, track, albumDir)
				r := resolver.AlbumTrackResult{Track: track, Err: err}
				if err == nil {
					r.Path, r.Peer, r.Format = res.FilePath, res.Peer, res.Format
					run.SetTrack(titles[i], "done", 100, nil, nil)
				}
				results = append(results, r)
			}
		}
		var count int
		var failed [][]any
		format := ""
		for i, r := range results {
			if r.Err != nil || r.Path == "" {
				reason := "no file downloaded"
				if r.Err != nil {
					reason = humanizeFailure(r.Err)
				}
				run.SetTrack(titles[i], "failed", 0, nil, &reason)
				failed = append(failed, []any{titles[i], reason})
				continue
			}
			res := resolver.DownloadResult{FilePath: r.Path, Track: tracks[i], Peer: r.Peer, Format: r.Format}
			if _, _, _, err := s.finishFile(body.RequestedBy, res, false); err != nil {
				reason := humanizeFailure(err)
				run.SetTrack(titles[i], "failed", 0, nil, &reason)
				failed = append(failed, []any{titles[i], reason})
				continue
			}
			if r.Format != "" {
				format = r.Format
			}
			count++
		}
		if count == 0 {
			first := ""
			if len(failed) > 0 && len(failed[0]) == 2 {
				first = fmt.Sprintf("%v: %v", failed[0][0], failed[0][1])
			}
			return nil, uds.NewHandlerError(uds.ErrDownloadFailed, fmt.Sprintf("album download failed: nothing downloaded (first failure: %s)", first))
		}
		return map[string]any{
			"count":     count,
			"total":     len(album.Tracks),
			"failed":    failed,
			"album_dir": albumDir,
			"format":    format,
			"source":    "soulseek",
		}, nil
	})
}

// splitArtistTitle splits "Artist - Title" (or "Artist: Title"); a
// query with no separator is treated as a title.
func splitArtistTitle(q string) (string, string) {
	for _, sep := range []string{" - ", " – ", ": "} {
		if i := strings.Index(q, sep); i > 0 {
			return strings.TrimSpace(q[:i]), strings.TrimSpace(q[i+len(sep):])
		}
	}
	return "", strings.TrimSpace(q)
}

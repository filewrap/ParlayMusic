package download

import (
	"context"
	"fmt"
	"strings"

	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/uds"
)

// handleDeezerCollection is download-all for one Deezer
// album/playlist/artist (lemonic spotifyHandlers download-all,
// port group C item 19): every track (cap MaxPlaylistTracks,
// truncated flagged) through the normal Deezer download path —
// full track with ARL, honest 30 s preview without — delivered as
// one ZIP (mode=zip, default) or a per-file list (mode=files),
// the download.spotify_playlist response shape.
func (s *Service) handleDeezerCollection(ctx context.Context, req uds.Request, body downloadRequest, kind, id string) (any, error) {
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "zip"
	}
	if mode != "zip" && mode != "files" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("unknown mode %q (want zip or files)", body.Mode))
	}
	if id == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "collection id is required")
	}
	label := "deezer " + kind + " " + id
	return s.runJob(ctx, req, "download.deezer", label, body.Async, func(ctx context.Context, run *Run, dest string) (map[string]any, error) {
		meta, err := resolver.CollectionMeta(ctx, kind, id)
		if err != nil {
			return nil, mapDownloadErr(err)
		}
		tracks, err := resolver.CollectionTracks(ctx, kind, id, MaxPlaylistTracks+1)
		if err != nil {
			return nil, mapDownloadErr(err)
		}
		if len(tracks) == 0 {
			return nil, uds.NewHandlerError(uds.ErrDownloadFailed, fmt.Sprintf("Deezer %s %q has no tracks", kind, meta.Title))
		}
		truncated := false
		if len(tracks) > MaxPlaylistTracks {
			tracks = tracks[:MaxPlaylistTracks]
			truncated = true
		}
		titles := make([]string, len(tracks))
		for i, t := range tracks {
			titles[i] = t.Artist + " - " + t.Title
		}
		run.SetTitles(titles)
		dest = s.destDirFor(ctx)
		var downloaded []string
		var failed []any
		for _, track := range tracks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			title := track.Artist + " - " + track.Title
			run.SetTrack(title, "downloading", 0, nil, nil)
			res, err := s.downloadTrack(ctx, run, track, dest)
			if err != nil {
				reason := humanizeFailure(err)
				run.SetTrack(title, "failed", 0, nil, &reason)
				failed = append(failed, []any{title, reason})
				continue
			}
			path, _, _, err := s.finishFile(body.RequestedBy, res, false)
			if err != nil {
				reason := humanizeFailure(err)
				run.SetTrack(title, "failed", 0, nil, &reason)
				failed = append(failed, []any{title, reason})
				continue
			}
			run.SetTrack(title, "done", 100, nil, nil)
			downloaded = append(downloaded, path)
		}
		if len(downloaded) == 0 {
			first := ""
			if len(failed) > 0 {
				if pair, ok := failed[0].([]any); ok && len(pair) == 2 {
					first = fmt.Sprintf("%v: %v", pair[0], pair[1])
				}
			}
			return nil, uds.NewHandlerError(uds.ErrDownloadFailed, fmt.Sprintf("nothing downloadable in this %s (first failure: %s)", kind, first))
		}
		data := map[string]any{
			"count": len(downloaded), "tracks": tracks,
			"truncated": truncated, "collection": meta,
			"failed": failed,
		}
		if mode == "zip" {
			zipPath, err := zipFiles(dest, downloaded)
			if err != nil {
				return nil, uds.NewHandlerError(uds.ErrDownloadFailed, fmt.Sprintf("zipping %s failed: %v", kind, err))
			}
			library.SharedIndex().Record(model.Track{
				ID: "deezer-" + kind + ":" + id, Title: meta.Title,
				Artist: meta.Artist, Source: "deezer",
			}, zipPath, statSize(zipPath))
			data["file_path"] = zipPath
			data["file_paths"] = nil
		} else {
			data["file_path"] = nil
			data["file_paths"] = downloaded
		}
		return data, nil
	})
}

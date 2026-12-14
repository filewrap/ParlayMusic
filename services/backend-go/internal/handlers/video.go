package handlers

// 720p video play (TODO1 group C; ParvatiMusic play.rs -v /
// iota.rs exact-id rule, TgMusicBot ffmpeg camera shape).
//
// /vplay resolves ONE exact YouTube id — the id in the URL/bare
// id the user named, or the top search hit for free text — and
// downloads that id at <=720p. Failure at any step (no hit,
// download error, no video stream, above cap) is an honest
// engine_unavailable; an audio stream is never substituted, the
// alternate-hit walk never runs, and the cross-source ladder
// never sees a video track (bindTrackAt guards).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
)

// videoMaxHeight is the /vplay cap.
const videoMaxHeight = 720

// resolveVideoTrack turns a /vplay query into a downloaded
// <=720p video track, or an honest error.
func (h *Handlers) resolveVideoTrack(ctx context.Context, query string) (model.Track, error) {
	q := strings.TrimSpace(query)
	videoID := resolver.ExtractYouTubeID(q)
	var hit *model.Track
	if videoID == "" {
		// Free text: the top YouTube search hit becomes the
		// exact id. No alternate-hit walk for video.
		hits, err := h.deps.Registry.Search(ctx, resolver.SourceYouTube, q, 1)
		if err != nil {
			return model.Track{}, fmt.Errorf("video search failed: %w", err)
		}
		if len(hits) == 0 {
			return model.Track{}, fmt.Errorf("no YouTube results for %q", q)
		}
		videoID = resolver.ExtractYouTubeID(hits[0].ID)
		if videoID == "" {
			videoID = hits[0].ID
		}
		if len(videoID) != 11 {
			return model.Track{}, fmt.Errorf("video search hit %q carries no exact video id", hits[0].ID)
		}
		hit = &hits[0]
	}
	dir := filepath.Join(h.deps.Config.Backend.DataDir, "video")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return model.Track{}, err
	}
	dl, err := h.deps.Registry.YtDlp().DownloadVideo(ctx, videoID, dir, videoMaxHeight)
	if err != nil {
		return model.Track{}, fmt.Errorf("video download failed for %s: %w", videoID, err)
	}
	if st, err := os.Stat(dl.FilePath); err != nil || st.Size() == 0 {
		return model.Track{}, fmt.Errorf("video download for %s produced no usable file", videoID)
	}
	track := model.Track{
		ID:          videoID,
		Title:       dl.Title,
		Source:      string(resolver.SourceYouTube),
		URL:         "https://www.youtube.com/watch?v=" + videoID,
		DurationSec: dl.Duration,
		Thumbnail:   "https://i.ytimg.com/vi/" + videoID + "/hqdefault.jpg",
		StreamURL:   dl.FilePath,
		Video:       true,
		VideoFile:   dl.FilePath,
		VideoHeight: dl.Height,
	}
	if hit != nil {
		if track.Title == "" {
			track.Title = hit.Title
		}
		track.Artist = hit.Artist
		if track.DurationSec == 0 {
			track.DurationSec = hit.DurationSec
		}
		if hit.Thumbnail != "" {
			track.Thumbnail = hit.Thumbnail
		}
	}
	if track.Title == "" {
		track.Title = videoID
	}
	return track, nil
}

// ensureCallForTrack joins the right call kind for track: a
// video track needs a video-enabled call (rejoining an
// audio-only call), an audio track the normal ensureCall.
func (h *Handlers) ensureCallForTrack(ctx context.Context, chatID int64, track model.Track) error {
	if track.Video {
		return h.deps.Voice.EnsureVideoCall(ctx, chatID)
	}
	return h.ensureCall(ctx, chatID)
}

package handlers

import (
	"context"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/resolver"
)

// The former /vplay implementation downloaded YouTube videos for Telegram.
// Report the supported local-player alternative before allocating any files.
func (h *Handlers) resolveVideoTrack(_ context.Context, query string) (model.Track, error) {
	return model.Track{}, resolver.YouTubePlaybackError(query)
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

package voice

// 720p video playback support (TODO1 group C; sources:
// TgMusicBot internal/calls/ffmpeg.go camera shell command,
// ParvatiMusic play.rs video flag + exact-id rule).
//
// The audio leg is unchanged: the DSP decodes the downloaded
// video file's audio track and pushes external PCM. The camera
// leg is an ntgcalls shell source running ffmpeg rawvideo
// (yuv420p, 30fps) over the same file. The join itself must be
// video-enabled (TDLib is_my_video_enabled, core side), so the
// Manager tracks per-chat join-video intent and whether the
// live call was joined with video; a video track starting in an
// audio-only call rejoins with video instead of silently
// playing audio-only.

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// cameraSpec is the pending camera source for one chat.
type cameraSpec struct {
	file     string
	startSec int64
}

// SetJoinVideoWanted records whether the next join for chatID
// must be video-enabled. main.go's JoinFunc reads it through
// JoinVideoWanted when building the UDS join_request.
func (m *Manager) SetJoinVideoWanted(chatID int64, video bool) {
	m.videoMu.Lock()
	defer m.videoMu.Unlock()
	if m.joinVideo == nil {
		m.joinVideo = map[int64]bool{}
	}
	m.joinVideo[chatID] = video
}

// JoinVideoWanted reports the pending join-video intent.
func (m *Manager) JoinVideoWanted(chatID int64) bool {
	m.videoMu.Lock()
	defer m.videoMu.Unlock()
	return m.joinVideo[chatID]
}

// SetCameraFile sets (or clears, with "") the camera file the
// next startStream binds. startSec is the seek offset the
// camera ffmpeg starts at, matching the audio DSP seek.
func (m *Manager) SetCameraFile(chatID int64, file string, startSec int64) {
	m.videoMu.Lock()
	defer m.videoMu.Unlock()
	if m.camera == nil {
		m.camera = map[int64]cameraSpec{}
	}
	if file == "" {
		delete(m.camera, chatID)
		return
	}
	m.camera[chatID] = cameraSpec{file: file, startSec: startSec}
}

func (m *Manager) cameraFor(chatID int64) (cameraSpec, bool) {
	m.videoMu.Lock()
	defer m.videoMu.Unlock()
	spec, ok := m.camera[chatID]
	return spec, ok
}

// VideoJoined reports whether chatID's live call was joined
// with video enabled.
func (m *Manager) VideoJoined(chatID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, ok := m.calls[chatID]
	return ok && call.State == StateConnected && call.VideoJoined
}

// EnsureVideoCall makes sure chatID has a connected,
// video-enabled call: join with video when no call exists,
// rejoin with video when the live call is audio-only, no-op
// when already video-joined. A failure is returned honestly —
// the caller must not bind the video track audio-only.
func (m *Manager) EnsureVideoCall(ctx context.Context, chatID int64) error {
	if m.VideoJoined(chatID) {
		return nil
	}
	m.SetJoinVideoWanted(chatID, true)
	if call, ok := m.Get(chatID); ok && call.State == StateConnected {
		// Audio-only call: leave and rejoin video-enabled.
		// Stop's async participant-leave is guarded against a
		// new call record, so the rejoin below is not left.
		if err := m.Stop(chatID); err != nil {
			return fmt.Errorf("voice: rejoin chat %d with video: stop audio call: %w", chatID, err)
		}
	}
	_, err := m.Join(ctx, chatID)
	return err
}

// probeVideoSize reads the first video stream's dimensions via
// ffprobe. ok=false when ffprobe is unavailable or the file has
// no video stream.
func probeVideoSize(file string) (int, int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "quiet", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "json", file).Output()
	if err != nil {
		return 0, 0, false
	}
	var parsed struct {
		Streams []struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &parsed) != nil || len(parsed.Streams) == 0 {
		return 0, 0, false
	}
	w, h := parsed.Streams[0].Width, parsed.Streams[0].Height
	return w, h, w > 0 && h > 0
}

// fitVideoSize fits w x h inside 1280x720 preserving aspect,
// with even dimensions (yuv420p requirement).
func fitVideoSize(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 1280, 720
	}
	if w > 1280 {
		h = h * 1280 / w
		w = 1280
	}
	if h > 720 {
		w = w * 720 / h
		h = 720
	}
	w &^= 1
	h &^= 1
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	return w, h
}

// shellQuote single-quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// cameraDescription builds the ntgcalls camera source for spec:
// ffmpeg decoding the file's video stream to rawvideo yuv420p
// at 30fps, scaled to the fitted size (TgMusicBot ffmpeg.go
// shape). The seek offset rides as input -ss (fast keyframe
// seek, matching the audio DSP's startSec).
func cameraDescription(spec cameraSpec) *VideoDescription {
	w, h, ok := probeVideoSize(spec.file)
	if !ok {
		w, h = 1280, 720
	}
	w, h = fitVideoSize(w, h)
	var b strings.Builder
	b.WriteString("ffmpeg -v quiet")
	if spec.startSec > 0 {
		b.WriteString(" -ss " + strconv.FormatInt(spec.startSec, 10))
	}
	fmt.Fprintf(&b, " -i %s -map 0:v:0 -an -vf scale=%d:%d -r 30 -pix_fmt yuv420p -f rawvideo pipe:1",
		shellQuote(spec.file), w, h)
	return &VideoDescription{
		MediaSource: MediaSourceShell,
		Width:       int16(w),
		Height:      int16(h),
		FPS:         30,
		Input:       b.String(),
		KeepOpen:    false,
	}
}

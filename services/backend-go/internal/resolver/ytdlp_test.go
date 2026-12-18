package resolver

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// requireLive skips the test unless PARLAY_LIVE_TEST=1.
func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("PARLAY_LIVE_TEST") != "1" {
		t.Skip("live test: set PARLAY_LIVE_TEST=1 to run")
	}
}

// requireYtDlpDaemon skips when the daemon's python cannot
// import yt_dlp (bare-metal checkout without the venv): the
// daemon is an external dependency, like ffmpeg in the dsp
// tests. Install: python3 -m venv scripts/yt-dlp-venv &&
// scripts/yt-dlp-venv/bin/pip install yt-dlp (or set
// PARLAY_YTDLP_PYTHON to a python that has yt_dlp).
func requireYtDlpDaemon(t *testing.T) {
	t.Helper()
	python, err := findYtDlpPython()
	if err != nil {
		t.Skipf("yt-dlp daemon unavailable: %v", err)
	}
	if err := exec.Command(python, "-c", "import yt_dlp").Run(); err != nil {
		t.Skipf("yt_dlp not importable by %s (create scripts/yt-dlp-venv with yt-dlp, or set PARLAY_YTDLP_PYTHON): %v", python, err)
	}
}

func TestYtDlpDaemonPingVersion(t *testing.T) {
	requireYtDlpDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client := NewYtDlpClient()
	defer client.Close()
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("daemon ping failed: %v", err)
	}
	ver, err := client.Version(ctx)
	if err != nil {
		t.Fatalf("daemon version failed: %v", err)
	}
	if ver == "" {
		t.Errorf("daemon version is empty")
	}
	t.Logf("yt-dlp daemon version: %s", ver)
	// Second ping proves the daemon is persistent (same process).
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("second daemon ping failed: %v", err)
	}
}

// TestYtDlpDaemonSurvivesCallerContextExpiry is the regression
// test for the Wave 2 verification finding: the daemon used to be
// spawned with exec.CommandContext(ctx, ...), so the boot
// warm-up's 30 s context killed the "persistent" daemon 30 s after
// startup and the next Extract failed with "write failed: broken
// pipe". The daemon must outlive the context that started it.
func TestYtDlpDaemonSurvivesCallerContextExpiry(t *testing.T) {
	requireYtDlpDaemon(t)
	client := NewYtDlpClient()
	defer client.Close()
	// Start the daemon with a context that expires in 3 s (the
	// boot warm-up shape, compressed — 3 s, not 1 s, because the
	// python + yt_dlp import alone takes ~0.7 s and a 1 s budget
	// flakes under load).
	short, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(short); err != nil {
		t.Fatalf("daemon ping failed: %v", err)
	}
	pid := client.cmd.Process.Pid
	time.Sleep(4 * time.Second) // past the starter context's expiry
	ctx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("daemon ping after starter context expired failed: %v (daemon died with its starter context)", err)
	}
	if client.cmd == nil || client.cmd.Process == nil || client.cmd.Process.Pid != pid {
		t.Fatalf("daemon process changed across pings (was pid %d)", pid)
	}
}

func TestYtDlpDaemonBadURLFailsHonestly(t *testing.T) {
	requireYtDlpDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := NewYtDlpClient()
	defer client.Close()
	_, err := client.Extract(ctx, "not a url at all")
	if err == nil {
		t.Fatalf("expected an error extracting a garbage URL")
	}
	t.Logf("garbage URL extract error (honest): %v", err)
}

// --- live tests (PARLAY_LIVE_TEST=1) -----------------------------------

func TestLiveJioSaavnSong(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := NewJioSaavnResolver()
	start := time.Now()
	track, err := res.Resolve(ctx, "jsvn:rjkrTnma")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("JioSaavn song resolve failed: %v", err)
	}
	t.Logf("JioSaavn /song resolve: %q in %s (stream %s)", track.Title, elapsed, track.StreamURL)
	if track.DurationSec != 268 {
		t.Errorf("duration = %d, want 268", track.DurationSec)
	}
	if !strings.Contains(track.StreamURL, "_320") {
		t.Errorf("stream URL = %q, want the 320_KBPS variant", track.StreamURL)
	}
}

func TestLiveJioSaavnSearch(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := NewJioSaavnResolver()
	start := time.Now()
	tracks, err := res.Search(ctx, "Kesariya", 3)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("JioSaavn search failed: %v", err)
	}
	t.Logf("JioSaavn search: %d results in %s", len(tracks), elapsed)
	if len(tracks) == 0 {
		t.Fatalf("no search results")
	}
	for _, tr := range tracks {
		if tr.DurationSec <= 0 {
			t.Errorf("track %q has no duration after enrichment", tr.Title)
		}
	}
}

func TestLiveDeezerPublicSearch(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := NewDeezerResolver()
	tracks, err := res.Search(ctx, "Daft Punk Get Lucky", 3)
	if err != nil {
		t.Fatalf("Deezer public search failed: %v", err)
	}
	if len(tracks) == 0 {
		t.Fatalf("no Deezer search results")
	}
	t.Logf("Deezer search top hit: %q by %q (preview %s)", tracks[0].Title, tracks[0].Artist, tracks[0].StreamURL)
}

func TestLiveNetEaseSearch(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := NewNetEaseResolver()
	tracks, err := res.Search(ctx, "Jay Chou", 3)
	if err != nil {
		t.Fatalf("NetEase search failed: %v", err)
	}
	if len(tracks) == 0 {
		t.Fatalf("no NetEase search results")
	}
	t.Logf("NetEase search top hit: %q by %q (auth %s)", tracks[0].Title, tracks[0].Artist, res.AuthMode())
}

func TestLiveLyricsLRCLib(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	lr := NewLyricsResolver(NewNetEaseResolver())
	res, err := lr.Lyrics(ctx, "Never Gonna Give You Up", "Rick Astley", "")
	if err != nil {
		t.Fatalf("LRCLib lyrics failed: %v", err)
	}
	if res.Lyrics == "" || res.Source != "lrclib" {
		t.Errorf("lyrics result = %+v", res)
	}
	t.Logf("LRCLib lyrics: %d chars, synced=%v", len(res.Lyrics), res.Synced)
}

func TestLiveRadioProbe(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	probe := ProbeStream(ctx, "https://ice1.somafm.com/groovesalad-128-mp3")
	t.Logf("radio probe groovesalad: %+v", probe)
	if !probe.Reachable {
		t.Errorf("SomaFM Groove Salad probe says unreachable: %s", probe.Probe)
	}
}

func TestLiveHonestFailures(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Spotify without creds.
	sp := NewSpotifyResolver(nil)
	_, err := sp.Resolve(ctx, "https://open.spotify.com/track/4uLU6hMCjMI75M1A2tKUQC")
	if err == nil || !strings.Contains(err.Error(), "SPOTIFY_CLIENT_ID") {
		t.Errorf("Spotify without creds: err = %v", err)
	}
	// Navidrome without config.
	nv := NewNavidromeResolver()
	_, err = nv.Search(ctx, "test", 3)
	if err == nil || !IsMissingCredential(err) {
		t.Errorf("Navidrome without config: err = %v", err)
	}
	// Soulseek without slskd.
	sl := NewSoulseekResolver()
	_, err = sl.Search(ctx, "test", 3)
	if err == nil || !strings.Contains(err.Error(), "slskd unreachable") {
		t.Errorf("Soulseek without slskd: err = %v", err)
	}
	// Deezer full-track URL without ARL.
	dz := NewDeezerResolver()
	_, _, err = dz.fullTrackURL(ctx, "123")
	if err == nil || !strings.Contains(err.Error(), "DEEZER_ARL") {
		t.Errorf("Deezer full-track without ARL: err = %v", err)
	}
}

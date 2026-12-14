package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/config"
	"parlay/backend-go/internal/lyrics"
	"parlay/backend-go/internal/ml"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/room"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
	"parlay/backend-go/internal/voice"
)

// allContractActions is the full 143-action surface: the 56 IPC
// actions of FINAL-ARCHITECTURE.md §10.1 plus the 9 OD-3 actions
// of phase3/actions-inventory.md §9 (E1–E7, E9, E12) plus
// quality.get (the Opus quality surface: effective-config read
// for /quality and the settings-panel quality section) plus
// vc.play_next, download.cancel_chat, vc.card (rows 67–69) plus
// po.status (row 70, PO-token health) plus the 6 livevoice.*
// actions (rows 71–76, Gemini Live voice, unification step 3)
// plus the 16 step-5 compass.*/membership.*/activity.* actions
// (rows 77–92) plus the 14 step-4 listenroom.* actions (rows
// 93–106) plus the 11 step-6 ml.* actions (rows 107–117,
// Parlay-ML) plus the 2 step-7 actions (rows 118–119:
// download.cleanup, library.stats) plus the 23 port-group-B
// actions (rows 120–143). It mirrors
// contracts/uds-protocol.md §4 exactly; if
// the protocol table grows, this list must grow with it.
var allContractActions = []string{
	// 56 contract actions (§10.1).
	"chat.settings",
	"download.deezer", "download.navidrome", "download.progress",
	"download.soulseek", "download.spotify", "download.spotify_playlist",
	"download.tiktok", "download.youtube",
	"fx.apply",
	"gui.now_playing", "gui.queue",
	"lemonic.download", "lemonic.search",
	"netease.download", "netease.lyrics", "netease.search",
	"queue.vote",
	"radio.list", "radio.start", "radio.status", "radio.stop",
	"search.inline", "search.query",
	"share.create", "share.resolve",
	"spotify.analyze", "spotify.details", "spotify.auth", "spotify.dislike",
	"spotify.now_playing", "spotify.resolve", "spotify.skip_check",
	"spotify.watch", "spotify.watches", "spotify.collection", "spotify.status",
	"vc.join", "vc.lyrics", "vc.mute", "vc.now_playing", "vc.progress",
	"vc.panel", "vc.pause", "vc.play", "vc.queue", "vc.radio", "vc.resume",
	"vc.seek", "vc.skip", "vc.stop", "vc.loop", "vc.shuffle", "vc.autoplay",
	"vc.autoplay_skip", "vc.volume",
	// 9 OD-3 actions (§9).
	"download.cancel", "library.delete", "mix.generate", "audio.recognize",
	"library.scan", "library.sharescan", "cache.clear", "download.prefs",
	"vc.play_file",
	// 1 quality action (Opus quality surface).
	"quality.get",
	// Rows 67–70 (play-next, per-chat download cancel, card
	// report, PO-token health).
	"vc.play_next", "download.cancel_chat", "vc.card", "po.status",
	// Rows 77–92: Compass broker + membership/activity (16 actions).
	"compass.prefs", "compass.status", "compass.suggestions",
	"compass.feedback", "compass.reset", "compass.delete",
	"compass.consent", "compass.event", "compass.delivery_result",
	"membership.event", "membership.list",
	"activity.update", "activity.get", "activity.list",
	"activity.transport", "activity.reset",
	// Rows 71–76: Gemini Live voice (6 actions).
	"livevoice.join", "livevoice.leave", "livevoice.status",
	"livevoice.persona", "livevoice.transport", "livevoice.participant",
	// Rows 93–106 (step 4 listen rooms, 14 actions).
	"listenroom.create", "listenroom.ensure_group", "listenroom.end_group",
	"listenroom.set_recovering", "listenroom.publish_playback",
	"listenroom.join", "listenroom.state", "listenroom.action",
	"listenroom.list", "listenroom.membership",
	"listenroom.callback_create", "listenroom.callback_get",
	"listenroom.callback_result", "listenroom.dm_consent",
	// Rows 107–117 (ml-python companion, step 6).
	"ml.recommend", "ml.feedback", "ml.prefs", "ml.why", "ml.dossier",
	"ml.feel_like", "ml.listen_to", "ml.status", "ml.digest",
	"ml.journal", "ml.resolve",
	// Rows 118–119 (step 7 source re-check).
	"download.cleanup", "library.stats",
	// Rows 120–142 (port group B, 2026-12-13: NetEase QR login,
	// file-id song cache + cache chat, library browse/maintain/
	// retag, upload/import intake, cross-service link resolver).
	"netease.login.qr", "netease.login.poll", "netease.login.status",
	"cache.song.put", "cache.song.get", "cache.song.delete",
	"cache.song.counts", "cache.chat.set", "cache.chat.get",
	"library.browse", "library.tags",
	"library.maintain.preview", "library.maintain.apply",
	"library.retag.preview", "library.retag.apply", "library.retag.stop",
	"upload.pending", "upload.keep", "upload.identify",
	"upload.import", "upload.reject", "upload.status",
	"link.resolve",
	// Row 143: vc.quality_live was registered but missing from
	// this list on the base branch (count test already red).
	"vc.quality_live",
	// Rows 144-150 (TODO1 group D: AI chatbot, rustify companion,
	// Music163 programme).
	"ai.chat", "ai.reset",
	"spotify.skippage", "spotify.magic", "spotify.profanity",
	"spotify.whitelist", "netease.programme",
}

// TestRegisterAllExactlyOnce runs the exact production wiring
// (registerAll, the same call main() makes) against a test server
// and proves every contract action is registered exactly once.
// uds.Server.Register overwrites silently on a duplicate, so the
// handler table alone cannot show a double registration — only
// RegistrationCount can, and this test fails on any count != 1
// (including the old download/handlers vc.play_file duplicate,
// which would have shown count 2).
func TestRegisterAllExactlyOnce(t *testing.T) {
	if len(allContractActions) != 150 {
		t.Fatalf("allContractActions has %d entries, want 150 — update it with contracts/uds-protocol.md §4", len(allContractActions))
	}
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "parlay.toml")
	if err := os.WriteFile(tomlPath, []byte("[backend]\ndata_dir = "+fmt.Sprintf("%q", dir)+"\n"), 0o600); err != nil {
		t.Fatalf("write parlay.toml: %v", err)
	}
	cfg, err := config.LoadFrom(tomlPath)
	if err != nil {
		t.Fatalf("config.LoadFrom: %v", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	reg := resolver.NewRegistry()
	defer reg.Close()
	client, err := voice.New()
	if err != nil {
		t.Fatalf("voice.New: %v", err)
	}
	defer client.Close()
	sock := filepath.Join(dir, "parlay-backend.sock")
	server := uds.NewServer(sock)
	voiceMgr := voice.NewManager(client, func(ctx context.Context, chatID int64, localSDP string) (string, int64, error) {
		return server.RequestJoin(ctx, chatID, localSDP)
	})
	rooms := room.NewManager(st, cfg.Limits.MaxQueueSize)
	lyr, err := lyrics.New(reg)
	if err != nil {
		t.Fatalf("lyrics.New: %v", err)
	}
	deps := app.New(st, cfg, reg, voiceMgr, server, rooms, lyr)
	deps.ML = ml.New(cfg.MlSocketPath(), st, server)

	registerAll(server, deps)

	// Exactly 143 contract actions + the protocol-level ping (144 registered).
	actions := server.Actions()
	if len(actions) != 144 {
		t.Fatalf("registered %d actions, want 151 (150 contract + ping): %v", len(actions), actions)
	}
	for _, action := range allContractActions {
		if n := server.RegistrationCount(action); n != 1 {
			t.Errorf("action %s registered %d times, want exactly 1", action, n)
		}
	}
	if n := server.RegistrationCount("ping"); n != 1 {
		t.Errorf("ping registered %d times, want exactly 1", n)
	}
	// No action outside the contract list may be registered.
	want := map[string]bool{"ping": true}
	for _, a := range allContractActions {
		want[a] = true
	}
	for _, a := range actions {
		if !want[a] {
			t.Errorf("unexpected registered action %q (not in the 143-action contract list)", a)
		}
	}
}

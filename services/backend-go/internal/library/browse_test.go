package library

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/config"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

func browseTestService(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{}
	cfg.Backend.DataDir = dir
	deps := &app.Deps{Store: st, Config: cfg}
	return NewServiceWithIndex(deps, NewIndex()), dir
}

func writeMP3(t *testing.T, path string) {
	t.Helper()
	// Minimal ID3v2.3 with one unknown frame + fake audio bytes.
	data := buildID3([]byte{0xFF, 0xFB, 0x90, 0x00, 1, 2, 3}, Tags{
		Title: "Old Title", Artist: "Old Artist",
	})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeFLAC(t *testing.T, path string) {
	t.Helper()
	// fLaC + STREAMINFO-ish block + comment via buildFLAC.
	base := append([]byte("fLaC"), 0x80, 0, 0, 4, 1, 2, 3, 4)
	base = append(base, 0xFF, 0xF8, 0x00) // fake frame sync
	data, err := buildFLAC(base, Tags{Title: "Flac Song", Artist: "Flac Artist"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTagsRoundTripMP3FLAC(t *testing.T) {
	dir := t.TempDir()
	mp3 := filepath.Join(dir, "song.mp3")
	writeMP3(t, mp3)
	if err := WriteTags(mp3, Tags{
		Title: "Gerua", Artist: "Arijit Singh", Album: "Dilwale",
		Genre: "Bollywood", Track: "3/7", Year: "2015",
		Lyrics: "rang de tu mohe gerua", Comment: "https://tidal.com/album/123",
	}); err != nil {
		t.Fatal(err)
	}
	tags, err := ReadTags(mp3)
	if err != nil || tags.Title != "Gerua" || tags.Artist != "Arijit Singh" ||
		tags.Album != "Dilwale" || tags.Track != "3/7" || tags.Year != "2015" ||
		tags.Lyrics != "rang de tu mohe gerua" || tags.Comment != "https://tidal.com/album/123" {
		t.Fatalf("mp3 tags: %+v err=%v", tags, err)
	}
	raw, _ := os.ReadFile(mp3)
	if raw[len(raw)-3] != 1 || raw[len(raw)-1] != 3 {
		t.Fatal("mp3 audio bytes not preserved")
	}

	flac := filepath.Join(dir, "song.flac")
	writeFLAC(t, flac)
	if err := WriteTags(flac, Tags{
		Title: "Gerua", Artist: "Arijit Singh", Album: "Dilwale", Track: "3",
	}); err != nil {
		t.Fatal(err)
	}
	tags, err = ReadTags(flac)
	if err != nil || tags.Title != "Gerua" || tags.Album != "Dilwale" || tags.Track != "3" {
		t.Fatalf("flac tags: %+v err=%v", tags, err)
	}
	raw, _ = os.ReadFile(flac)
	if string(raw[:4]) != "fLaC" {
		t.Fatal("flac magic lost")
	}
	if err := WriteTags(filepath.Join(dir, "x.m4a"), Tags{}); err == nil {
		t.Fatal("m4a write must refuse honestly")
	}
}

func TestSongCacheCountsAndChat(t *testing.T) {
	svc, _ := browseTestService(t)
	cache := svc.songCache()
	for _, e := range []SongCacheEntry{
		{ID: "yt:1", FileID: "fid1", Title: "A", FromUserID: 7, FromChatID: -100},
		{ID: "yt:2", FileID: "fid2", Title: "B", FromUserID: 7, FromChatID: -200},
		{ID: "ne:3", FileID: "fid3", Title: "C", FromUserID: 8, FromChatID: -100},
	} {
		if err := cache.Put(e); err != nil {
			t.Fatal(err)
		}
	}
	total, byUser, byChat := cache.Counts(7, -100)
	if total != 3 || byUser != 2 || byChat != 2 {
		t.Fatalf("counts %d %d %d", total, byUser, byChat)
	}
	if e, ok := cache.Get("1"); !ok || e.FileID != "fid1" {
		t.Fatalf("yt: prefix lookup: %+v %v", e, ok)
	}
	if err := cache.SetCacheChatID(-999); err != nil {
		t.Fatal(err)
	}
	if cache.CacheChatID() != -999 {
		t.Fatal("cache chat not stored")
	}
	if title, ok, _ := cache.Delete("yt:2"); !ok || title != "B" {
		t.Fatalf("delete: %q %v", title, ok)
	}
}

func TestBrowseMaintainRetag(t *testing.T) {
	svc, dir := browseTestService(t)
	libDir := filepath.Join(dir, "library", "Arijit Singh", "Dilwale")
	mp3 := filepath.Join(libDir, "03 - Gerua.mp3")
	writeMP3(t, mp3) // tags: Old Title / Old Artist, no album
	flac := filepath.Join(libDir, "04 - Janam Janam.flac")
	writeFLAC(t, flac)
	svc.index.Record(model.Track{ID: "yt:g", Title: "Gerua", Artist: "Arijit Singh", Source: "youtube"}, mp3, 100)

	out, err := svc.handleBrowse(context.Background(), uds.Request{})
	if err != nil {
		t.Fatal(err)
	}
	browse := out.(map[string]any)
	if len(browse["tracks"].([]browseTrack)) != 2 {
		t.Fatalf("browse tracks: %+v", browse["tracks"])
	}

	// Maintain fill-only: album filled, existing title kept.
	out, err = svc.handleMaintainPreview(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"scope":"u1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	prev := out.(map[string]any)
	if prev["count"].(int) == 0 {
		t.Fatal("maintain preview empty")
	}
	previewID := prev["preview_id"].(string)
	// Changed-on-disk refusal.
	if err := os.WriteFile(mp3, append(mustRead(t, mp3), 0x00), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.handleMaintainApply(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"preview_id":"` + previewID + `","scope":"u1"}`),
	}); err == nil {
		t.Fatal("apply must refuse changed file")
	}

	// Fresh preview + apply works.
	out, err = svc.handleMaintainPreview(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"scope":"u1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	previewID = out.(map[string]any)["preview_id"].(string)
	out, err = svc.handleMaintainApply(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"preview_id":"` + previewID + `","scope":"u1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["applied"].(int) == 0 {
		t.Fatal("maintain applied nothing")
	}
	tags, _ := ReadTags(mp3)
	if tags.Album != "Dilwale" {
		t.Fatalf("album not filled: %+v", tags)
	}
	if tags.Title != "Old Title" {
		t.Fatalf("fill-only must keep title: %+v", tags)
	}

	// Retag replaces managed fields from proposal.
	out, err = svc.handleRetagPreview(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"query":"gerua","scope":"u1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	previewID = out.(map[string]any)["preview_id"].(string)
	if _, err := svc.handleRetagApply(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"preview_id":"` + previewID + `","scope":"u1"}`),
	}); err != nil {
		t.Fatal(err)
	}
	tags, _ = ReadTags(mp3)
	if tags.Title != "Gerua" || tags.Artist != "Arijit Singh" {
		t.Fatalf("retag did not replace: %+v", tags)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

package resolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildSoulseekQueriesLadder(t *testing.T) {
	got := buildSoulseekQueries("Björk", "Jóga (Remastered)")
	want := []string{"Björk Jóga", "Jóga", "Bjork Joga", "Joga"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ladder = %v, want %v", got, want)
	}
	// Plain ASCII: primary + title-only only.
	got = buildSoulseekQueries("Radiohead", "Creep")
	if strings.Join(got, "|") != "Radiohead Creep|Creep" {
		t.Fatalf("plain ladder = %v", got)
	}
	// Symbol-soup title: junk rescue + artist-only appended.
	got = buildSoulseekQueries("Aphex Twin", "★★★ Windowlicker ★★★")
	joined := strings.Join(got, "|")
	if !strings.Contains(joined, "Aphex Twin Windowlicker") ||
		!strings.HasSuffix(joined, "|Aphex Twin") {
		t.Fatalf("junk ladder = %v", got)
	}
}

func TestAsciiFold(t *testing.T) {
	if got := asciiFold("Björk — Jóga Æther ß"); got != "Bjork — Joga Aether ss" {
		t.Fatalf("fold = %q", got)
	}
	// Cyrillic kept.
	if got := asciiFold("Кино"); got != "Кино" {
		t.Fatalf("cyrillic fold = %q", got)
	}
}

func TestLossyGate(t *testing.T) {
	cases := []struct {
		name string
		br   int
		want bool
	}{
		{"a.mp3", 255, false}, {"a.mp3", 256, true},
		{"a.mp3", 320, true}, {"a.m4a", 0, true},
		{"a.ogg", 500, false}, {"a.opus", 256, false},
		{"a.wav", 1411, false}, {"a.aiff", 1411, false},
		{"a.flac", 0, false},
	}
	for _, c := range cases {
		if got := isAcceptableLossy(slskdFile{Filename: c.name, BitRate: c.br}); got != c.want {
			t.Errorf("%s %dkbps acceptable=%v want %v", c.name, c.br, got, c.want)
		}
	}
}

func TestFolderJointAssignment(t *testing.T) {
	folder := peerFolder{Username: "peer", Directory: "Artist/Album", Files: []slskdFile{
		{Username: "peer", Filename: `Artist\Album\01 - One.flac`, LengthSeconds: 200, BitDepth: 16, SampleRate: 44100},
		{Username: "peer", Filename: `Artist\Album\02 - Two.flac`, LengthSeconds: 210, BitDepth: 16, SampleRate: 44100},
		{Username: "peer", Filename: `Artist\Album\03 - Three.flac`, LengthSeconds: 999, BitDepth: 16, SampleRate: 44100},
	}}
	matched, missing := matchFolderToTracks(folder,
		[]int{201, 209, 220}, []string{"One", "Two", "Three"})
	if missing != 1 || matched[0] == nil || matched[1] == nil || matched[2] != nil {
		t.Fatalf("matched=%v missing=%d", matched, missing)
	}
	// A file is never assigned twice.
	folder.Files = folder.Files[:1]
	matched, missing = matchFolderToTracks(folder,
		[]int{200, 200}, []string{"One", "One"})
	assigned := 0
	for _, m := range matched {
		if m != nil {
			assigned++
		}
	}
	if assigned != 1 || missing != 1 {
		t.Fatalf("double assignment: matched=%v missing=%d", matched, missing)
	}
}

func TestModalQualityAndLockOrder(t *testing.T) {
	mk := func(name string, bd, sr int) *slskdFile {
		return &slskdFile{Filename: name, BitDepth: bd, SampleRate: sr}
	}
	bd, sr := modalQuality([]*slskdFile{
		mk("a.flac", 16, 44100), mk("b.flac", 24, 96000), mk("c.flac", 16, 44100),
	})
	if bd != 16 || sr != 44100 {
		t.Fatalf("modal = %d/%d", bd, sr)
	}
	hi := slskdFile{Filename: "hi.flac", BitDepth: 24, SampleRate: 96000}
	lock := slskdFile{Filename: "lock.flac", BitDepth: 16, SampleRate: 44100}
	cands := []scoredTrack{
		{Result: hi, Sources: []slskdFile{hi}},
		{Result: lock, Sources: []slskdFile{lock}},
	}
	ordered := orderQualityLocked(cands, 16, 44100)
	if ordered[0].Result.Filename != "lock.flac" {
		t.Fatalf("lock order = %v", ordered[0].Result.Filename)
	}
	// No lock match: ranked order preserved.
	ordered = orderQualityLocked(cands, 16, 48000)
	if ordered[0].Result.Filename != "hi.flac" {
		t.Fatalf("no-match order changed: %v", ordered[0].Result.Filename)
	}
}

func TestSoulseekPMClient(t *testing.T) {
	var sentTo, sentBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/conversations"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"username": "peer1", "messages": []map[string]any{
					{"id": "1", "message": "hi", "direction": "incoming", "timestamp": "2026-12-14T00:00:00Z"},
					{"id": "2", "message": "yo", "direction": "outgoing", "timestamp": "2026-12-14T00:01:00Z"},
				}},
			})
		case r.Method == http.MethodPost:
			sentTo = r.URL.Path
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sentBody, _ = body["message"].(string)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	s := &SoulseekResolver{baseURL: srv.URL}
	convs, err := s.Conversations(context.Background())
	if err != nil || len(convs) != 1 || len(convs[0].Messages) != 2 {
		t.Fatalf("conversations = %+v err=%v", convs, err)
	}
	if convs[0].Messages[0].Direction != "incoming" ||
		convs[0].Messages[1].Direction != "outgoing" {
		t.Fatalf("direction parse wrong: %+v", convs[0].Messages)
	}
	if err := s.SendPrivateMessage(context.Background(), "peer1", "hello"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if !strings.HasSuffix(sentTo, "/conversations/peer1") || sentBody != "hello" {
		t.Fatalf("sent to %q body %q", sentTo, sentBody)
	}
}

func TestValidateVideoDownload(t *testing.T) {
	ok := VideoDownload{FilePath: "/tmp/v.mp4", ID: "dQw4w9WgXcQ", Height: 720, VCodec: "avc1"}
	if err := ValidateVideoDownload(ok, "dQw4w9WgXcQ", 720); err != nil {
		t.Fatalf("valid rejected: %v", err)
	}
	for _, bad := range []VideoDownload{
		{FilePath: "/tmp/v.mp4", ID: "aaaaaaaaaaa", Height: 720, VCodec: "avc1"},
		{FilePath: "/tmp/v.mp4", ID: "dQw4w9WgXcQ", Height: 1080, VCodec: "avc1"},
		{FilePath: "/tmp/v.mp4", ID: "dQw4w9WgXcQ", Height: 720, VCodec: "none"},
		{ID: "dQw4w9WgXcQ", Height: 720, VCodec: "avc1"},
	} {
		if err := ValidateVideoDownload(bad, "dQw4w9WgXcQ", 720); err == nil {
			t.Errorf("invalid accepted: %+v", bad)
		}
	}
}

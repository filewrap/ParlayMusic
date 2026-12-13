package upload

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/config"
	"parlay/backend-go/internal/library"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

func testUploadService(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{}
	cfg.Backend.DataDir = dir
	cfg.Backend.UploadToken = "test-token"
	return NewService(&app.Deps{Store: st, Config: cfg}), dir
}

func makeZip(t *testing.T, path string, members map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range members {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIntakeZipKeepAndIdentify(t *testing.T) {
	svc, dir := testUploadService(t)
	uploadDir := svc.uploadDir()
	zipPath := filepath.Join(uploadDir, "Arijit Singh - Dilwale.zip")
	makeZip(t, zipPath, map[string]string{
		"01 - Arijit Singh - Gerua.mp3": "fake-audio-1",
		"02 - Arijit Singh - Janam.mp3": "fake-audio-2",
		"cover.jpg":                     "fake-jpeg",
		"../evil.mp3":                   "evil",
		"notes.exe":                     "nope",
	})
	// Zip-slip member must reject the whole entry.
	if _, err := svc.processEntry(zipPath); err == nil {
		t.Fatal("zip-slip must be rejected")
	}
	if _, err := os.Stat(filepath.Join(uploadDir, rejectedDir, "Arijit Singh - Dilwale.zip")); err != nil {
		t.Fatalf("rejected entry not parked: %v", err)
	}

	zipPath2 := filepath.Join(uploadDir, "Arijit Singh - Dilwale.zip")
	makeZip(t, zipPath2, map[string]string{
		"01 - Arijit Singh - Gerua.mp3": "fake-audio-1",
		"02 - Arijit Singh - Janam.mp3": "fake-audio-2",
		"cover.jpg":                     "fake-jpeg",
	})
	p, err := svc.processEntry(zipPath2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Audio) != 2 || len(p.Sidecars) != 1 {
		t.Fatalf("pending: %+v", p)
	}
	if pending := svc.listPending(); len(pending) != 1 {
		t.Fatalf("pending list: %d", len(pending))
	}
	out, err := svc.handleIdentify(context.Background(), uds.Request{
		Payload: json.RawMessage(`{"id":"` + p.ID + `"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	res := out.(map[string]any)
	if res["imported"].(int) != 2 || res["artist"] != "Arijit Singh" {
		t.Fatalf("identify result: %+v", res)
	}
	albumDir := filepath.Join(dir, "library", "Arijit Singh", "Dilwale")
	for _, name := range []string{"01 - Gerua.mp3", "cover.jpg"} {
		if _, err := os.Stat(filepath.Join(albumDir, name)); err != nil {
			t.Errorf("filed %s missing: %v", name, err)
		}
	}
	if pending := svc.listPending(); len(pending) != 0 {
		t.Fatal("pending not cleared after import")
	}
	// Index recorded the tracks.
	if _, ok := library.SharedIndex().GetByPath(filepath.Join(albumDir, "01 - Gerua.mp3")); !ok {
		t.Fatal("index missing imported track")
	}
}

func TestScanStable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "album.zip")
	if err := os.WriteFile(path, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	ready, sizes := scanStable(dir, map[string]int64{})
	if len(ready) != 0 {
		t.Fatal("first sighting must not be ready")
	}
	ready, _ = scanStable(dir, sizes)
	if len(ready) != 1 {
		t.Fatal("stable size must be ready on second tick")
	}
}

func TestWebUploadTokenAndLanding(t *testing.T) {
	svc, _ := testUploadService(t)
	mux := http.NewServeMux()
	svc.Mount(mux)

	post := func(token string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "song.mp3")
		_, _ = fw.Write([]byte("fake-audio"))
		_ = mw.Close()
		req := httptest.NewRequest("POST", "/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := post("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	rec := post("test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("good token: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(svc.uploadDir(), "song.mp3")); err != nil {
		t.Fatalf("uploaded file not landed: %v", err)
	}
}

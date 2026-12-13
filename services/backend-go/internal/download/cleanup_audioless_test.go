package download

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupAudioless(t *testing.T) {
	root := t.TempDir()
	// Release with audio: kept whole.
	writeFile(t, filepath.Join(root, "Artist", "Album", "01.flac"), "audio")
	writeFile(t, filepath.Join(root, "Artist", "Album", "cover.jpg"), "img")
	// Audioless release: sidecars only, parent artist empties too.
	writeFile(t, filepath.Join(root, "Gone", "Empty Album", "cover.jpg"), "img!")
	writeFile(t, filepath.Join(root, "Gone", "Empty Album", "info.nfo"), "nfo")
	// Loose file at root: untouched (root never removed).
	writeFile(t, filepath.Join(root, "loose.txt"), "x")

	dry := cleanupAudioless(root, true, nil)
	if dry.DirsRemoved != 2 || dry.Removed != 2 {
		t.Fatalf("dry run: %+v", dry)
	}
	if _, err := os.Stat(filepath.Join(root, "Gone")); err != nil {
		t.Fatal("dry run must not delete")
	}
	res := cleanupAudioless(root, false, nil)
	if res.DirsRemoved != 2 || res.Removed != 2 || res.Bytes != 7 {
		t.Fatalf("run: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "Gone")); !os.IsNotExist(err) {
		t.Fatal("audioless artist folder must be gone")
	}
	if _, err := os.Stat(filepath.Join(root, "Artist", "Album", "01.flac")); err != nil {
		t.Fatal("audio release must survive")
	}
	if _, err := os.Stat(filepath.Join(root, "loose.txt")); err != nil {
		t.Fatal("root files untouched")
	}
	// Protected folder (live run) survives even when audioless.
	writeFile(t, filepath.Join(root, "Live", "Wip", "cover.jpg"), "img")
	res = cleanupAudioless(root, false, func(dir string) bool {
		return filepath.Base(dir) == "Wip" || filepath.Base(dir) == "Live"
	})
	if res.DirsRemoved != 0 {
		t.Fatalf("protected: %+v", res)
	}
}

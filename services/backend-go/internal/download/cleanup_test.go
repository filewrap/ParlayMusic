package download

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupIdleProtectsIndexedAndYoung(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-3 * time.Hour)
	write := func(name string, mtime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	orphan := write("orphan.mp3", old)
	indexed := write("indexed.mp3", old)
	young := write("young.mp3", now)
	protected := func(p string) bool { return p == normalizePath(indexed) }

	dry := cleanupIdle(dir, 2*time.Hour, true, protected, now)
	if dry.Removed != 1 || dry.Bytes != 5 || dry.Kept != 2 {
		t.Fatalf("dry = %+v", dry)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatal("dry run must not delete")
	}
	res := cleanupIdle(dir, 2*time.Hour, false, protected, now)
	if res.Removed != 1 || res.Kept != 2 {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan must be removed")
	}
	for _, p := range []string{indexed, young} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s must survive: %v", p, err)
		}
	}
}

// Recursive sweep + playing hold (item 30): orphans in album
// subdirectories are reclaimed; a held (playing/queued) file
// survives however old it is.
func TestCleanupIdleRecursiveAndHeld(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-5 * time.Hour)
	sub := filepath.Join(dir, "album")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path string) string {
		if err := os.WriteFile(path, []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		return path
	}
	orphan := write(filepath.Join(sub, "orphan.mp3"))
	held := write(filepath.Join(sub, "playing.mp3"))
	protected := func(p string) bool { return p == normalizePath(held) }
	res := cleanupIdle(dir, 2*time.Hour, false, protected, now)
	if res.Removed != 1 || res.Kept != 1 {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("subdirectory orphan must be removed")
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatalf("held playing file must survive: %v", err)
	}
	if normalizePath("https://example.invalid/x.mp3") != "" {
		t.Fatal("URL must not normalise to a local path")
	}
}

package replymedia

import (
	"io"
	"os"
	"parlay/backend-go/internal/store"
	"path/filepath"
	"testing"
)

func TestRoomScopedFileSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "Voice.ogg")
	if err := os.WriteFile(file, []byte("OggS-local-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	rel, err := Validate(root, file)
	if err != nil || rel != "Voice.ogg" {
		t.Fatal(rel, err)
	}
	state := t.TempDir()
	db, err := store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := Remember(db, 42, "file:tg-id", rel); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f, err := Open(db, root, 42, "file:tg-id")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil || string(b) != "OggS-local-fixture" {
		t.Fatal(err)
	}
	if _, err := Open(db, root, 99, "file:tg-id"); !os.IsNotExist(err) {
		t.Fatal("unrelated room returned a media reference:", err)
	}
}

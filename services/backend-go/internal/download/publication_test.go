package download

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentPublicationKeepsBothFiles(t *testing.T) {
	dest := t.TempDir()
	var wg sync.WaitGroup
	paths := make([]string, 2)
	for i, content := range []string{"one", "two"} {
		stage := filepath.Join(dest, ".jobs", content)
		if err := os.MkdirAll(stage, 0700); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(stage, "track.mp3")
		if err := os.WriteFile(src, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := map[string]any{"file_path": src}
			if err := publishStaged(data, stage, dest, nil); err != nil {
				t.Error(err)
				return
			}
			paths[i] = data["file_path"].(string)
		}()
	}
	wg.Wait()
	if paths[0] == paths[1] {
		t.Fatal(paths)
	}
	for i, want := range []string{"one", "two"} {
		got, err := os.ReadFile(paths[i])
		if err != nil || string(got) != want {
			t.Fatal(string(got), err)
		}
	}
}
func TestMissingResultRollsBackLinksButKeepsOriginal(t *testing.T) {
	dest := t.TempDir()
	stage := filepath.Join(dest, ".jobs", "test")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(stage, "real.mp3")
	if err := os.WriteFile(src, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := publishStaged(map[string]any{"file_paths": []string{filepath.Join(stage, "absent.mp3")}}, stage, dest, nil); err == nil {
		t.Fatal("missing file reported as success")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "real.mp3")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

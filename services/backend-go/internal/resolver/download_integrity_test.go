package resolver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlyCompleteHTTPMediaIsPublished(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name            string
		size            int64
		broken, pre, ok bool
	}{
		{"normal", 2048, false, false, true}, {"missing-last-kib", 3072, false, false, false},
		{"transport-failure", -1, true, false, false}, {"no-replace", 2048, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := bytes.Repeat([]byte{0x23}, 2048)
			var body io.Reader = bytes.NewReader(data)
			if tt.broken {
				body = io.MultiReader(body, brokenMedia{})
			}
			client := &http.Client{Transport: youtubeFixture(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(body), ContentLength: tt.size}, nil
			})}
			dir := t.TempDir()
			dest := filepath.Join(dir, "sample.mp3")
			if tt.pre {
				if err := os.WriteFile(dest, []byte("existing"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			done := false
			_, err := downloadHTTPClient(ctx, Track{Source: "file"}, dir, "sample.mp3", "https://example.invalid/sample?key=fixture", "test", nil, func(p Progress) {
				if p.Phase == "done" {
					done = true
				}
			}, client)
			if (err == nil) != tt.ok || done != tt.ok {
				t.Fatalf("error=%v done=%v", err, done)
			}
			contents, readErr := os.ReadFile(dest)
			if tt.ok && (readErr != nil || !bytes.Equal(contents, data)) {
				t.Fatal("missing completed file")
			}
			if tt.pre && string(contents) != "existing" {
				t.Fatal("overwrote existing output")
			}
			if !tt.ok && !tt.pre && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal("published incomplete file")
			}
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".parlay-part-") {
					t.Fatal("partial file leaked")
				}
			}
		})
	}
}

type brokenMedia struct{}

func (brokenMedia) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

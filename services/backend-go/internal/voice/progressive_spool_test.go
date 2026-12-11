package voice

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A slow-drip CDN must not block openSource until the whole track
// lands: playback starts after the initial buffer while the rest
// downloads in the background (2026-12-11 vc.play deadline).
func TestProgressiveSpoolStartsBeforeFullDownload(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		chunk := make([]byte, 64<<10)
		chunk[0] = 0xFF
		for i := 0; i < 16; i++ { // 1MiB total
			if i == 8 {
				<-release // second half only after test says so
			}
			_, _ = w.Write(chunk)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	r, err := openSource(ctx, srv.URL+"/track.mp3")
	if err != nil {
		t.Fatalf("openSource: %v", err)
	}
	defer r.Close()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("openSource blocked %v waiting for full download", elapsed)
	}
	// First bytes readable while download still gated.
	buf := make([]byte, 1024)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("read initial: %v", err)
	}
	close(release)
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if got := len(rest) + len(buf); got != 1<<20 {
		t.Fatalf("total bytes %d, want %d", got, 1<<20)
	}
	// Seek back within downloaded bytes.
	if _, err := r.(io.Seeker).Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek: %v", err)
	}
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("read after seek: %v", err)
	}
}

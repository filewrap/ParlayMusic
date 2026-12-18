package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"parlay/backend-go/internal/dsp"
	"parlay/backend-go/internal/dsp/fake"
	"parlay/backend-go/internal/uds"
	"parlay/backend-go/internal/voice"
)

// synthJoinFunc is the test-only stand-in for the core's TDLib
// joinVideoChat step (Phase 5's E2E probes use the same shape):
// it answers the Manager's Join with the remote transport JSON
// ntgcalls expects — ufrag/pwd, one host candidate, the local
// DTLS fingerprint — except the candidate points at
// 127.0.0.1:9, so no media ever leaves the box and no real peer
// is involved. ntg_connect accepts the params structurally and
// the call reaches StateConnected; the feed pump then pushes
// real DSP frames into the external source exactly as it does on
// a live call. This is a test double for the join handshake, not
// a production path: production joins come from the core over
// the UDS JoinRequest.
func synthJoinFunc(t *testing.T) voice.JoinFunc {
	t.Helper()
	return func(ctx context.Context, chatID int64, localSDP string) (string, int64, error) {
		var local struct {
			Fingerprints []struct {
				Hash        string `json:"hash"`
				Fingerprint string `json:"fingerprint"`
			} `json:"fingerprints"`
		}
		if err := json.Unmarshal([]byte(localSDP), &local); err != nil {
			return "", 0, fmt.Errorf("synth join: unmarshal local params: %w", err)
		}
		remote := map[string]any{
			"transport": map[string]any{
				"ufrag": "remoteUfrag",
				"pwd":   "remotePwd0123456789abcdef",
				"candidates": []map[string]any{{
					"ip": "127.0.0.1", "port": "9", "type": "host",
					"generation": "0", "protocol": "udp",
					"priority": "2122260223", "foundation": "1", "network": "0",
				}},
				"fingerprints": local.Fingerprints,
			},
			"audio": map[string]any{
				"payload-types": []map[string]any{{"id": 111, "name": "opus", "clockrate": 48000, "channels": 2}},
				"rtp-hdrexts":   []any{},
			},
			"video": map[string]any{
				"payload-types": []map[string]any{{"id": 96, "name": "VP8", "clockrate": 90000}},
				"rtp-hdrexts":   []any{},
			},
		}
		b, err := json.Marshal(remote)
		if err != nil {
			return "", 0, err
		}
		return string(b), 4242, nil
	}
}

// firstWriteGate holds each active HTTP response at its first body write.
type firstWriteGate struct {
	http.ResponseWriter
	ctx     context.Context
	ready   chan<- struct{}
	release <-chan struct{}
	once    sync.Once
}

func (w *firstWriteGate) Write(p []byte) (int, error) {
	w.once.Do(func() {
		select {
		case w.ready <- struct{}{}:
		default:
		}
		select {
		case <-w.release:
		case <-w.ctx.Done():
		}
	})
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

// TestStreamWhilePlaying verifies that the voice feed sends PCM
// while six HTTP responses are writing full/ranged FLAC bodies for
// the same chat. Decoder input bytes cannot witness playback: even
// the test decoder may read ahead and deliver frames without reading.
func TestStreamWhilePlaying(t *testing.T) {
	e := newTestEnvWithJoin(t, "", synthJoinFunc(t))
	chatID := int64(-1001)

	flacPath, flacData := renderAudio(t, "flac", 5)
	// Start through the real handler so resume knows which feed is attached
	// to the room. Both playback and FLAC serving use local test media only.
	_, toneData := renderAudio(t, "wav", 30)
	tonePath := filepath.Join(e.dataDir, "concurrent-tone.wav")
	if err := os.WriteFile(tonePath, toneData, 0600); err != nil {
		t.Fatal(err)
	}
	if dsp.Linked() {
		e.voiceM.SetDSP(dsp.New())
	} else {
		e.voiceM.SetDSP(fake.Engine{})
	}
	feedEnded := make(chan error, 1)
	e.voiceM.OnFeedEnd(func(id int64, err error) {
		if id == chatID {
			select {
			case feedEnded <- err:
			default:
			}
		}
	})
	payload, err := json.Marshal(map[string]any{
		"chat_id": chatID, "file_path": tonePath, "kind": "audio", "duration_sec": 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	startCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	_, err = e.srv.dispatch.Dispatch(startCtx, uds.Request{Action: "vc.play_file", ChatID: chatID, HasChatID: true, Payload: payload})
	cancel()
	if err != nil {
		t.Fatalf("vc.play_file: %v", err)
	}
	t.Cleanup(func() { _ = e.voiceM.Stop(chatID) })
	track, ok := e.rooms.Current(chatID)
	if !ok || track.Source != "file" {
		t.Fatalf("expected a local file track, got %+v (found=%v)", track, ok)
	}
	e.index.Record(track, flacPath, int64(len(flacData)))

	frames := func() int64 {
		return e.voiceM.StreamStats(chatID).Frames
	}
	waitForProgress := func(start int64) int64 {
		t.Helper()
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			if n := frames(); n > start {
				return n
			}
			select {
			case err := <-feedEnded:
				t.Fatalf("voice feed ended before additional PCM: %v", err)
			case <-timeout.C:
				t.Fatalf("no PCM sent after frame %d", start)
			case <-tick.C:
			}
		}
	}
	waitForProgress(0)
	raw, err := e.srv.dispatch.Dispatch(t.Context(), uds.Request{Action: "vc.stream_stats", ChatID: chatID, HasChatID: true, Payload: json.RawMessage(fmt.Sprintf("{\"chat_id\":%d}", chatID))})
	if err != nil {
		t.Fatalf("music telemetry: %v", err)
	}
	st, ok := raw.(voice.StreamTelemetry)
	if !ok || st.State != "connected" || st.Frames <= 0 || st.SourceAverageBPS != int64(len(toneData))*8/30 || st.OpusTargetBPS <= 0 || st.TelegramWireBPS != nil {
		t.Fatalf("wrong source or outgoing bitrate in dispatched stats: %+v", raw)
	}

	const clients = 6
	writing := make(chan struct{}, clients)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHTTP := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHTTP()
	handler := e.srv.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&firstWriteGate{ResponseWriter: w, ctx: r.Context(), ready: writing, release: release}, r)
	}))
	t.Cleanup(srv.Close)

	// Concurrent window: 6 clients, 10 requests each, mixing
	// full-body and ranged GETs. Every response must be
	// byte-identical to the cached FLAC file.
	var wg sync.WaitGroup
	errs := make(chan string, 100)
	ranges := []string{"", "bytes=0-99", "bytes=1000-1999", fmt.Sprintf("bytes=%d-", len(flacData)-1000)}
	for w := 0; w < clients; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				rng := ranges[(worker+i)%len(ranges)]
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/stream/%d/flac", srv.URL, chatID), nil)
				if err != nil {
					errs <- fmt.Sprintf("worker %d: new request: %v", worker, err)
					return
				}
				req.Header.Set("Authorization", "Bearer "+testOperatorKey)
				if rng != "" {
					req.Header.Set("Range", rng)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					errs <- fmt.Sprintf("worker %d: do: %v", worker, err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					errs <- fmt.Sprintf("worker %d: read: %v", worker, err)
					return
				}
				wantStatus := http.StatusOK
				if rng != "" {
					wantStatus = http.StatusPartialContent
				}
				if resp.StatusCode != wantStatus {
					errs <- fmt.Sprintf("worker %d range %q: status=%d, want %d", worker, rng, resp.StatusCode, wantStatus)
					return
				}
				var want []byte
				switch rng {
				case "":
					want = flacData
				case "bytes=0-99":
					want = flacData[0:100]
				case "bytes=1000-1999":
					want = flacData[1000:2000]
				default:
					want = flacData[len(flacData)-1000:]
				}
				if !bytes.Equal(body, want) {
					errs <- fmt.Sprintf("worker %d range %q: body differs from cached FLAC (%d bytes, want %d)", worker, rng, len(body), len(want))
					return
				}
			}
		}(w)
	}
	t.Cleanup(wg.Wait)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for range clients {
		select {
		case <-writing:
		case <-timeout.C:
			t.Fatal("not all six HTTP responses started writing")
		}
	}
	startFrames := frames()
	duringFrames := waitForProgress(startFrames)
	releaseHTTP()
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	// The feed must still be live after the HTTP window.
	select {
	case err := <-feedEnded:
		t.Errorf("feed ended during the HTTP window: err=%v", err)
	default:
	}
	call, ok := e.voiceM.Get(chatID)
	if !ok || call.FeedEnded {
		t.Errorf("call after HTTP window: %+v ok=%v, want live feed", call, ok)
	}

	// A control action works mid-stream: pause answers 200 and
	// the room is paused.
	rec := e.post(t, "/api/v1/pause", `{"chat_id":-1001}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pause mid-stream status=%d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	np, _ := body["now_playing"].(map[string]any)
	if np["is_paused"] != true {
		t.Fatalf("pause mid-stream did not pause: %v", np)
	}
	// Allow a frame already in flight at the pause boundary to finish.
	time.Sleep(30 * time.Millisecond)
	pausedFrames := frames()
	time.Sleep(80 * time.Millisecond)
	if got := frames(); got != pausedFrames {
		t.Fatalf("paused feed sent %d additional frames", got-pausedFrames)
	}
	rec = e.post(t, "/api/v1/resume", `{"chat_id":-1001}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume status=%d: %s", rec.Code, rec.Body.String())
	}
	if got := frames(); got < pausedFrames {
		t.Fatalf("resume reset the live feed from %d to %d frames", pausedFrames, got)
	}
	waitForProgress(pausedFrames)
	t.Logf("stream-while-playing: 60 byte-identical responses; %d additional PCM frames sent with all six clients writing; pause stopped and resume restarted PCM", duringFrames-startFrames)
}

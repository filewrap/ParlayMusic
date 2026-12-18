package livevoice

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Minimal server-side WebSocket for GeminiSocket tests: upgrade,
// read masked client frames, write unmasked server frames.
type wsTestServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	headers  http.Header
	received []map[string]any
	conn     net.Conn
	reader   *bufio.Reader
	ready    chan struct{}
	once     sync.Once
}

func newWSTestServer(t *testing.T) *wsTestServer {
	t.Helper()
	s := &wsTestServer{ready: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *wsTestServer) url() string {
	return "ws" + strings.TrimPrefix(s.srv.URL, "http")
}

func (s *wsTestServer) handle(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	h := sha1.New()
	h.Write([]byte(r.Header.Get("Sec-WebSocket-Key")))
	h.Write(wsGUID)
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	_ = rw.Flush()
	s.mu.Lock()
	s.headers = r.Header.Clone()
	s.conn = conn
	s.reader = rw.Reader
	s.mu.Unlock()
	s.once.Do(func() { close(s.ready) })
	// Read client frames until close.
	for {
		payload, opcode, err := readClientFrame(rw.Reader)
		if err != nil {
			return
		}
		if opcode == wsOpClose {
			return
		}
		if opcode != wsOpText {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(payload, &msg); err == nil {
			s.mu.Lock()
			s.received = append(s.received, msg)
			s.mu.Unlock()
		}
	}
}

func readClientFrame(r *bufio.Reader) ([]byte, byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, 0, err
	}
	opcode := head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(r, ext); err != nil {
			return nil, 0, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(r, ext); err != nil {
			return nil, 0, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, 0, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, 0, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, opcode, nil
}

// send writes one unmasked server text frame.
func (s *wsTestServer) send(t *testing.T, payload string) {
	t.Helper()
	<-s.ready
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	data := []byte(payload)
	var header []byte
	header = append(header, 0x80|wsOpText)
	switch {
	case len(data) < 126:
		header = append(header, byte(len(data)))
	case len(data) <= 0xFFFF:
		header = append(header, 126, byte(len(data)>>8), byte(len(data)))
	default:
		header = append(header, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(len(data)))
		header = append(header, ext[:]...)
	}
	if _, err := conn.Write(append(header, data...)); err != nil {
		t.Fatalf("server send: %v", err)
	}
}

func (s *wsTestServer) frames() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.received...)
}

func testSocketOptions(endpoint string) SocketOptions {
	return SocketOptions{
		Endpoint:      endpoint,
		BackoffBase:   time.Millisecond,
		BackoffMax:    5 * time.Millisecond,
		PingInterval:  time.Hour,
		SetupTimeout:  2 * time.Second,
		MaxReconnects: 2,
	}
}

func TestAPIKeySocketSetupAudioContext(t *testing.T) {
	server := newWSTestServer(t)
	socket := NewAPIKeySocket("test-key", SessionConfiguration{
		Model:             "gemini-test-live",
		SystemInstruction: "persona text",
		Voice:             "Sulafat",
		ResponseModality:  ModalityAudio,
	}, testSocketOptions(server.url()))
	// Setup completes once the server answers.
	go func() {
		// Wait for the setup frame, then complete setup.
		for {
			if len(server.frames()) > 0 {
				server.send(t, `{"setupComplete":{}}`)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := socket.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if socket.Transport() != TransportAPIKey || socket.Model() != "gemini-test-live" {
		t.Fatalf("transport/model = %q/%q", socket.Transport(), socket.Model())
	}
	server.mu.Lock()
	key := server.headers.Get("x-goog-api-key")
	server.mu.Unlock()
	if key != "test-key" {
		t.Fatal("api key must travel in the x-goog-api-key header")
	}
	frames := server.frames()
	setup, _ := frames[0]["setup"].(map[string]any)
	if setup["model"] != "models/gemini-test-live" {
		t.Fatalf("setup model = %v", setup["model"])
	}
	// Audio + context frames.
	socket.SendAudio([]byte{1, 2, 3, 4})
	socket.SendContext("Abhi Asha bol rahe hain.")
	waitFor(t, "audio+context frames", func() bool { return len(server.frames()) >= 3 })
	frames = server.frames()
	if _, ok := frames[1]["realtimeInput"]; !ok {
		t.Fatalf("frame 1 = %v, want realtimeInput", frames[1])
	}
	cc, _ := frames[2]["clientContent"].(map[string]any)
	if cc == nil || cc["turnComplete"] != false {
		t.Fatalf("context frame = %v, want clientContent turnComplete=false", frames[2])
	}
	// Inbound reply: audio + turn complete.
	pcm := base64.StdEncoding.EncodeToString([]byte{9, 9, 9, 9})
	server.send(t, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"`+pcm+`"}}]},"turnComplete":true}}`)
	select {
	case ev := <-socket.Events():
		if ev.Kind != ReplyAudio || len(ev.PCM) != 4 {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no audio event")
	}
	select {
	case ev := <-socket.Events():
		if ev.Kind != ReplyTurnComplete {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no turn-complete event")
	}
}

func TestTokenSocketRespectsMintModel(t *testing.T) {
	mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"tok-xyz","model":"gemini-constrained-model"}`))
	}))
	defer mint.Close()
	server := newWSTestServer(t)
	source := NewEphemeralTokenSource(mint.URL, TokenSourceOptions{})
	socket := NewTokenSocket(source, SessionConfiguration{
		Model: "gemini-configured-model",
		Voice: "Puck",
	}, testSocketOptions(server.url()))
	go func() {
		for {
			if len(server.frames()) > 0 {
				server.send(t, `{"setupComplete":{}}`)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := socket.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if socket.Model() != "gemini-constrained-model" {
		t.Fatalf("model = %q, want the mint-response model", socket.Model())
	}
	setup, _ := server.frames()[0]["setup"].(map[string]any)
	if setup["model"] != "models/gemini-constrained-model" {
		t.Fatalf("setup model = %v, want mint model", setup["model"])
	}
}

func TestSocketSetupQuotaError(t *testing.T) {
	server := newWSTestServer(t)
	socket := NewAPIKeySocket("test-key", SessionConfiguration{Model: "m"},
		testSocketOptions(server.url()))
	go func() {
		for {
			if len(server.frames()) > 0 {
				server.send(t, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	err := socket.Open(context.Background())
	if err == nil || !IsQuota(err) {
		t.Fatalf("open err = %v, want quota-class", err)
	}
	socket.Close()
}

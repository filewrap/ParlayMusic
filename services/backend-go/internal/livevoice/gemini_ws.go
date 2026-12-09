package livevoice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GeminiLiveSocket (voice/gemini_ws.py + voice/gemini.py):
// VoiceProvider over the raw Gemini Live WebSocket, both legs.
//
//   - Token leg ("token", primary): BidiGenerateContentConstrained
//     authenticated with an ephemeral access token
//     (?access_token=…). The mint-response model is respected:
//     when the mint endpoint constrains the token to a model,
//     the session opens with that model, not the configured one
//     (Parlay ignored it — port fix).
//   - API-key leg ("apikey", fallback): BidiGenerateContent
//     authenticated with the API key in the x-goog-api-key
//     header (never in the URL, so it cannot reach a log).
//     Parlay's leg used the google-genai SDK; the wire protocol
//     is identical, and speaking it directly is what gives this
//     leg send_context (speaker/roster injection), which the
//     SDK leg silently lacked.
//
// Resilience: periodic WebSocket pings keep the socket alive;
// on a receive error it reconnects with exponential backoff,
// replaying the session resumption handle when the server gave
// one and otherwise opening a fresh session. Only after the
// reconnect budget (5 token / 3 apikey, Parlay's numbers) is
// spent does it surface an unrecoverable loss. A quota-class
// failure (RESOURCE_EXHAUSTED / 429 / quota close) is terminal
// for the leg at once instead of burning reconnects, so the
// fallback wrapper can auto-retry the other transport.
//
// Wire contract (v1alpha, JSON frames):
//   - First client frame: {"setup": {...}}, server replies
//     {"setupComplete": {}}.
//   - Input: {"realtimeInput": {"mediaChunks": [{"mimeType":
//     "audio/pcm;rate=16000", "data": "<base64 PCM>"}]}}.
//   - Context: {"clientContent": {"turns": [{"role": "user",
//     "parts": [{"text": "..."}]}], "turnComplete": false}}
//     injects text without forcing a reply.
//   - Output: {"serverContent": {"modelTurn": {"parts":
//     [{"inlineData": {"data": "<base64 PCM>"}}]},
//     "turnComplete": bool, "interrupted": bool}}.
//   - Resumption: {"sessionResumptionUpdate": {"newHandle":
//     "..."}} persisted and replayed via
//     setup.sessionResumption.handle on reconnect.
//
// PCM contract both legs: 16 kHz mono in, 24 kHz mono out.

const (
	GeminiInputRate  = 16000
	GeminiOutputRate = 24000

	// DefaultModel is the native-audio default (Parlay
	// voice/gemini.py DEFAULT_MODEL), overridable with
	// GEMINI_LIVE_MODEL.
	DefaultModel = "gemini-2.5-flash-native-audio-preview-12-2025"
)

const geminiInputMime = "audio/pcm;rate=16000"

const (
	constrainedEndpoint = "wss://generativelanguage.googleapis.com/ws/" +
		"google.ai.generativelanguage.v1alpha.GenerativeService.BidiGenerateContentConstrained"
	plainEndpoint = "wss://generativelanguage.googleapis.com/ws/" +
		"google.ai.generativelanguage.v1alpha.GenerativeService.BidiGenerateContent"
)

// Transport names.
const (
	TransportToken  = "token"
	TransportAPIKey = "apikey"
	TransportAuto   = "auto"
)

// SocketOptions tunes a GeminiSocket; zero values take the
// Parlay defaults. Endpoint overrides exist for tests.
type SocketOptions struct {
	Endpoint      string
	MaxReconnects int
	BackoffBase   time.Duration
	BackoffMax    time.Duration
	PingInterval  time.Duration
	SetupTimeout  time.Duration
}

// GeminiSocket streams audio to Gemini Live over a raw
// WebSocket and yields its reply.
type GeminiSocket struct {
	transport string
	tokens    *EphemeralTokenSource
	apiKey    string
	config    SessionConfiguration
	opts      SocketOptions

	mu           sync.Mutex
	ws           *wsConn
	resumeHandle string
	model        string // effective model of the open session
	closed       bool
	opened       bool
	termErr      error

	events    chan ReplyEvent
	done      chan struct{}
	closeOnce sync.Once

	sentChunks     int64
	sentBytes      int64
	recvAudioChunk int64
	recvAudioBytes int64
}

// NewTokenSocket builds the ephemeral-token transport.
func NewTokenSocket(tokens *EphemeralTokenSource, config SessionConfiguration, opts SocketOptions) *GeminiSocket {
	if opts.MaxReconnects <= 0 {
		opts.MaxReconnects = 5
	}
	return newGeminiSocket(TransportToken, tokens, "", config, opts)
}

// NewAPIKeySocket builds the API-key transport.
func NewAPIKeySocket(apiKey string, config SessionConfiguration, opts SocketOptions) *GeminiSocket {
	if opts.MaxReconnects <= 0 {
		opts.MaxReconnects = 3
	}
	return newGeminiSocket(TransportAPIKey, nil, apiKey, config, opts)
}

func newGeminiSocket(transport string, tokens *EphemeralTokenSource, apiKey string, config SessionConfiguration, opts SocketOptions) *GeminiSocket {
	if opts.BackoffBase <= 0 {
		opts.BackoffBase = 500 * time.Millisecond
	}
	if opts.BackoffMax <= 0 {
		opts.BackoffMax = 8 * time.Second
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = 20 * time.Second
	}
	if opts.SetupTimeout <= 0 {
		opts.SetupTimeout = 15 * time.Second
	}
	if config.Model == "" {
		config.Model = DefaultModel
	}
	if config.ResponseModality == "" {
		config.ResponseModality = ModalityAudio
	}
	return &GeminiSocket{
		transport: transport,
		tokens:    tokens,
		apiKey:    apiKey,
		config:    config,
		opts:      opts,
		model:     config.Model,
		events:    make(chan ReplyEvent, 64),
		done:      make(chan struct{}),
	}
}

// InputRate is 16 kHz.
func (s *GeminiSocket) InputRate() int { return GeminiInputRate }

// OutputRate is 24 kHz.
func (s *GeminiSocket) OutputRate() int { return GeminiOutputRate }

// Transport names the leg.
func (s *GeminiSocket) Transport() string { return s.transport }

// Model is the effective model (mint-response model on the
// token leg once minted).
func (s *GeminiSocket) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// Events is the reply stream.
func (s *GeminiSocket) Events() <-chan ReplyEvent { return s.events }

// Err is the terminal error after Events closes (nil on a clean
// Close).
func (s *GeminiSocket) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.termErr
}

func (s *GeminiSocket) modelName() string {
	model := s.Model()
	if strings.HasPrefix(model, "models/") {
		return model
	}
	return "models/" + model
}

func (s *GeminiSocket) setupMessage() map[string]any {
	modality := "AUDIO"
	if s.config.ResponseModality == ModalityText {
		modality = "TEXT"
	}
	generation := map[string]any{"responseModalities": []string{modality}}
	if s.config.Voice != "" {
		generation["speechConfig"] = map[string]any{
			"voiceConfig": map[string]any{
				"prebuiltVoiceConfig": map[string]any{"voiceName": s.config.Voice},
			},
		}
	}
	setup := map[string]any{"model": s.modelName(), "generationConfig": generation}
	if s.config.SystemInstruction != "" {
		setup["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": s.config.SystemInstruction}},
		}
	}
	s.mu.Lock()
	handle := s.resumeHandle
	s.mu.Unlock()
	if handle != "" {
		setup["sessionResumption"] = map[string]any{"handle": handle}
	} else {
		setup["sessionResumption"] = map[string]any{}
	}
	return map[string]any{"setup": setup}
}

// Open connects and starts the receive loop.
func (s *GeminiSocket) Open(ctx context.Context) error {
	s.mu.Lock()
	if s.opened {
		s.mu.Unlock()
		return &ProviderError{Msg: "Gemini Live socket is already open"}
	}
	s.closed = false
	s.mu.Unlock()
	if err := s.connect(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.opened = true
	s.mu.Unlock()
	go s.readLoop()
	go s.pingLoop()
	return nil
}

func (s *GeminiSocket) connect(ctx context.Context) error {
	endpoint := s.opts.Endpoint
	headers := http.Header{}
	if s.transport == TransportToken {
		minted, err := s.tokens.Token(ctx, false)
		if err != nil {
			return classifyQuota("could not open Gemini Live socket", err)
		}
		if minted.Model != "" {
			s.mu.Lock()
			s.model = minted.Model
			s.mu.Unlock()
		}
		if endpoint == "" {
			endpoint = constrainedEndpoint
		}
		sep := "?"
		if strings.Contains(endpoint, "?") {
			sep = "&"
		}
		endpoint = endpoint + sep + "access_token=" + url.QueryEscape(minted.Token)
	} else {
		if endpoint == "" {
			endpoint = plainEndpoint
		}
		headers.Set("x-goog-api-key", s.apiKey)
	}
	ws, err := dialWebSocket(ctx, endpoint, headers)
	if err != nil {
		// A rejected token is worth one forced re-mint on the
		// next attempt; invalidate so reconnects don't replay a
		// dead cached token.
		if s.transport == TransportToken {
			s.tokens.Invalidate()
		}
		return classifyQuota("could not open Gemini Live socket", err)
	}
	s.mu.Lock()
	s.ws = ws
	resume := s.resumeHandle != ""
	s.mu.Unlock()
	setup := s.setupMessage()
	log.Printf("livevoice: Gemini Live (%s) sending setup (model=%s, modality=%s, voice=%s, resume=%v)",
		s.transport, s.Model(), s.config.ResponseModality, voiceOrDefault(s.config.Voice), resume)
	raw, _ := json.Marshal(setup)
	if err := ws.WriteText(raw); err != nil {
		s.teardown()
		return classifyQuota("could not open Gemini Live socket", err)
	}
	if err := s.awaitSetupComplete(ws); err != nil {
		s.teardown()
		return err
	}
	log.Printf("livevoice: Gemini Live socket open (transport=%s, model=%s)", s.transport, s.Model())
	return nil
}

func voiceOrDefault(v string) string {
	if v == "" {
		return "<default>"
	}
	return v
}

func (s *GeminiSocket) awaitSetupComplete(ws *wsConn) error {
	ws.SetReadDeadline(time.Now().Add(s.opts.SetupTimeout))
	defer ws.SetReadDeadline(time.Time{})
	// The server may send a resumption update before
	// setupComplete; read a few frames until setup completes.
	for i := 0; i < 4; i++ {
		raw, err := ws.ReadMessage()
		if err != nil {
			return classifyQuota("could not open Gemini Live socket", err)
		}
		message, err := decodeGeminiFrame(raw)
		if err != nil {
			return err
		}
		if errObj, ok := message["error"]; ok {
			return classifyQuota("Gemini Live setup failed", errors.New(summarizeFrame(errObj)))
		}
		if update, ok := message["sessionResumptionUpdate"].(map[string]any); ok {
			if handle, _ := update["newHandle"].(string); handle != "" {
				s.mu.Lock()
				s.resumeHandle = handle
				s.mu.Unlock()
			}
			continue
		}
		if _, ok := message["setupComplete"]; ok {
			return nil
		}
		log.Printf("livevoice: Gemini Live first frame was not setupComplete: %s", summarizeFrame(message))
		return nil
	}
	return &ProviderError{Msg: "Gemini Live setup did not complete"}
}

// Close closes the session. Safe to call more than once, and
// before Open.
func (s *GeminiSocket) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		opened := s.opened
		sent, sentBytes := s.sentChunks, s.sentBytes
		recv, recvBytes := s.recvAudioChunk, s.recvAudioBytes
		s.mu.Unlock()
		close(s.done)
		if opened {
			log.Printf("livevoice: Gemini Live (%s) closing (sent %d chunks/%d bytes, recv %d audio chunks/%d bytes)",
				s.transport, sent, sentBytes, recv, recvBytes)
		}
		s.teardown()
		if !opened {
			close(s.events)
		}
	})
}

func (s *GeminiSocket) teardown() {
	s.mu.Lock()
	ws := s.ws
	s.ws = nil
	s.mu.Unlock()
	if ws != nil {
		ws.Close()
	}
}

func (s *GeminiSocket) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *GeminiSocket) currentWS() *wsConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ws
}

// SendAudio streams one input PCM chunk. Best-effort: a send
// failure is swallowed and the receive loop owns reconnection.
func (s *GeminiSocket) SendAudio(pcm []byte) {
	ws := s.currentWS()
	if ws == nil || s.isClosed() || len(pcm) == 0 {
		return
	}
	frame := map[string]any{
		"realtimeInput": map[string]any{
			"mediaChunks": []map[string]any{
				{"mimeType": geminiInputMime, "data": base64.StdEncoding.EncodeToString(pcm)},
			},
		},
	}
	raw, _ := json.Marshal(frame)
	if err := ws.WriteText(raw); err != nil {
		log.Printf("livevoice: live socket send failed; receive loop will reconnect: %v", err)
		return
	}
	s.mu.Lock()
	s.sentChunks++
	s.sentBytes += int64(len(pcm))
	n, total := s.sentChunks, s.sentBytes
	s.mu.Unlock()
	if n == 1 {
		log.Printf("livevoice: Gemini Live first outbound audio chunk sent (%d bytes)", len(pcm))
	} else if n%100 == 0 {
		log.Printf("livevoice: Gemini Live outbound audio: %d chunks, %d bytes total", n, total)
	}
}

// SendContext injects a text turn as context without forcing a
// reply. turnComplete is false so the model incorporates the
// text (e.g. who is now speaking) but does not treat it as a
// prompt to answer. Best-effort.
func (s *GeminiSocket) SendContext(text string) {
	ws := s.currentWS()
	if ws == nil || s.isClosed() || text == "" {
		return
	}
	frame := map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{"role": "user", "parts": []map[string]any{{"text": text}}},
			},
			"turnComplete": false,
		},
	}
	raw, _ := json.Marshal(frame)
	if err := ws.WriteText(raw); err != nil {
		log.Printf("livevoice: live socket context send failed: %v", err)
	}
}

func (s *GeminiSocket) pingLoop() {
	ticker := time.NewTicker(s.opts.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		if ws := s.currentWS(); ws != nil {
			_ = ws.WritePing()
		}
	}
}

// readLoop yields reply events, reconnecting across drops and
// session time-limits.
func (s *GeminiSocket) readLoop() {
	defer close(s.events)
	reconnects := 0
	for !s.isClosed() {
		err := s.readOnce(&reconnects)
		if s.isClosed() {
			return
		}
		if err != nil && IsQuota(err) {
			// Quota is terminal for this leg: the fallback
			// wrapper retries the other transport once.
			s.setTermErr(err)
			return
		}
		if err != nil {
			log.Printf("livevoice: Gemini Live socket receive error: %v", err)
		}
		reconnects++
		if reconnects > s.opts.MaxReconnects {
			s.setTermErr(&ProviderError{Msg: "Gemini Live socket lost and could not be resumed"})
			return
		}
		s.teardown()
		select {
		case <-s.done:
			return
		case <-time.After(backoffDelay(s.opts.BackoffBase, s.opts.BackoffMax, reconnects)):
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = s.connect(ctx)
		cancel()
		if err != nil {
			if IsQuota(err) {
				s.setTermErr(err)
				return
			}
			// Keep trying until the attempt budget is spent; a
			// fresh session (no resume handle) is fine if
			// resumption is unavailable.
			log.Printf("livevoice: Gemini Live reconnect attempt %d failed: %v", reconnects, err)
			continue
		}
		log.Printf("livevoice: Gemini Live socket resumed (attempt %d)", reconnects)
	}
}

func (s *GeminiSocket) setTermErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.termErr == nil {
		s.termErr = err
	}
}

// readOnce translates one socket's message stream into reply
// events. It returns the error that ended the stream (nil when
// the socket simply went away cleanly).
func (s *GeminiSocket) readOnce(reconnects *int) error {
	ws := s.currentWS()
	if ws == nil {
		return nil
	}
	for {
		raw, err := ws.ReadMessage()
		if err != nil {
			var closeErr *wsCloseError
			if errors.As(err, &closeErr) && (closeErr.Code == 1011 || looksLikeQuota(closeErr.Reason)) {
				return classifyQuota("Gemini Live session closed", err)
			}
			return err
		}
		*reconnects = 0 // a clean message resets the failure budget
		message, err := decodeGeminiFrame(raw)
		if err != nil {
			return err
		}
		if errObj, ok := message["error"]; ok {
			return classifyQuota("Gemini Live error", errors.New(summarizeFrame(errObj)))
		}
		if update, ok := message["sessionResumptionUpdate"].(map[string]any); ok {
			if handle, _ := update["newHandle"].(string); handle != "" {
				s.mu.Lock()
				s.resumeHandle = handle
				s.mu.Unlock()
				log.Printf("livevoice: Gemini Live session resumption handle updated")
			}
		}
		if goAway, ok := message["goAway"]; ok {
			log.Printf("livevoice: Gemini Live goAway received: %s", summarizeFrame(goAway))
		}
		content, ok := message["serverContent"].(map[string]any)
		if !ok {
			continue
		}
		if interrupted, _ := content["interrupted"].(bool); interrupted {
			log.Printf("livevoice: Gemini Live turn interrupted")
			if !s.emit(InterruptedEvent()) {
				return nil
			}
		}
		if modelTurn, ok := content["modelTurn"].(map[string]any); ok {
			parts, _ := modelTurn["parts"].([]any)
			for _, partAny := range parts {
				part, ok := partAny.(map[string]any)
				if !ok {
					continue
				}
				if text, _ := part["text"].(string); text != "" {
					if len(text) > 200 {
						text = text[:200]
					}
					log.Printf("livevoice: Gemini Live text part: %s", text)
				}
				inline, _ := part["inlineData"].(map[string]any)
				data, _ := inline["data"].(string)
				if data == "" {
					continue
				}
				pcm, err := base64.StdEncoding.DecodeString(data)
				if err != nil {
					continue
				}
				s.mu.Lock()
				s.recvAudioChunk++
				s.recvAudioBytes += int64(len(pcm))
				first := s.recvAudioChunk == 1
				s.mu.Unlock()
				if first {
					mime, _ := inline["mimeType"].(string)
					log.Printf("livevoice: Gemini Live first inbound audio part (%d bytes, mime=%s)", len(pcm), mime)
				}
				if !s.emit(AudioEvent(pcm)) {
					return nil
				}
			}
		}
		if turnComplete, _ := content["turnComplete"].(bool); turnComplete {
			s.mu.Lock()
			recv, recvBytes := s.recvAudioChunk, s.recvAudioBytes
			s.mu.Unlock()
			log.Printf("livevoice: Gemini Live turnComplete (recv %d audio chunks/%d bytes this session)", recv, recvBytes)
			if !s.emit(TurnCompleteEvent()) {
				return nil
			}
		}
	}
}

func (s *GeminiSocket) emit(event ReplyEvent) bool {
	select {
	case s.events <- event:
		return true
	case <-s.done:
		return false
	}
}

// backoffDelay is the exponential backoff (capped) for the
// given 1-based reconnect attempt.
func backoffDelay(base, max time.Duration, attempt int) time.Duration {
	delay := base << (attempt - 1)
	if delay > max || delay <= 0 {
		return max
	}
	return delay
}

// summarizeFrame renders a compact, log-safe view of a frame
// without dumping raw audio.
func summarizeFrame(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "<unserializable frame>"
	}
	if len(raw) > 500 {
		return string(raw[:500]) + "...(truncated)"
	}
	return string(raw)
}

func decodeGeminiFrame(raw []byte) (map[string]any, error) {
	var message map[string]any
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, &ProviderError{Msg: "invalid Gemini Live frame", Err: err}
	}
	if message == nil {
		message = map[string]any{}
	}
	return message, nil
}

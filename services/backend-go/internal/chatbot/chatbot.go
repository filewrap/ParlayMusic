// Package chatbot is the Parvati AI text chatbot (TODO1 group D,
// auditB Parvati chatbot.rs): OpenAI-compatible provider chain from
// env (AI_BASE_URL/AI_API_KEY/AI_MODEL, then GROQ_*, OPENROUTER_*,
// OPENAI_*), 12-message history per chat, 2s per-user cooldown.
// History persists in the store todo1d bucket. No provider
// configured = honest engine_unavailable, never a fake reply.
package chatbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Service struct {
	store  *store.Store
	client *http.Client
	// baseURL/key/model overridable in tests.
	baseURL, apiKey, model string

	mu       sync.Mutex
	cooldown map[int64]time.Time
}

func providerFromEnv() (base, key, model string) {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	if get("AI_API_KEY") != "" {
		return firstNonEmpty(get("AI_BASE_URL"), "https://api.openai.com/v1"),
			get("AI_API_KEY"), firstNonEmpty(get("AI_MODEL"), "gpt-4o-mini")
	}
	if get("GROQ_API_KEY") != "" {
		return "https://api.groq.com/openai/v1", get("GROQ_API_KEY"),
			firstNonEmpty(get("GROQ_MODEL"), "llama-3.3-70b-versatile")
	}
	if get("OPENROUTER_API_KEY") != "" {
		return "https://openrouter.ai/api/v1", get("OPENROUTER_API_KEY"),
			firstNonEmpty(get("OPENROUTER_MODEL"), "openai/gpt-4o-mini")
	}
	if get("OPENAI_API_KEY") != "" {
		return firstNonEmpty(get("OPENAI_BASE_URL"), "https://api.openai.com/v1"),
			get("OPENAI_API_KEY"), firstNonEmpty(get("OPENAI_MODEL"), "gpt-4o-mini")
	}
	return "", "", ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Register wires ai.chat / ai.reset.
func Register(s *uds.Server, d *app.Deps) {
	base, key, model := providerFromEnv()
	svc := &Service{
		store: d.Store, baseURL: strings.TrimRight(base, "/"),
		apiKey: key, model: model,
		client:   &http.Client{Timeout: 45 * time.Second},
		cooldown: map[int64]time.Time{},
	}
	s.Register("ai.chat", svc.handleChat)
	s.Register("ai.reset", svc.handleReset)
}

func historyKey(chatID int64) string {
	return fmt.Sprintf("chatbot:%d", chatID)
}

func (s *Service) loadHistory(chatID int64) []message {
	raw, ok, err := s.store.KVGet(store.BucketTodo1D, historyKey(chatID))
	if err != nil || !ok {
		return nil
	}
	var h []message
	_ = json.Unmarshal(raw, &h)
	return h
}

func (s *Service) saveHistory(chatID int64, h []message) {
	if len(h) > 12 {
		h = h[len(h)-12:]
	}
	raw, _ := json.Marshal(h)
	_ = s.store.KVPut(store.BucketTodo1D, historyKey(chatID), raw)
}

func (s *Service) handleReset(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		ChatID int64 `json:"chat_id"`
	}
	if err := json.Unmarshal(req.Payload, &body); err != nil || body.ChatID == 0 {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "chat_id required")
	}
	_ = s.store.KVDelete(store.BucketTodo1D, historyKey(body.ChatID))
	return map[string]any{"cleared": true}, nil
}

func (s *Service) handleChat(ctx context.Context, req uds.Request) (any, error) {
	var body struct {
		ChatID int64  `json:"chat_id"`
		UserID int64  `json:"user_id"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal(req.Payload, &body); err != nil ||
		body.ChatID == 0 || strings.TrimSpace(body.Text) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "chat_id and text required")
	}
	if s.apiKey == "" {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"no AI provider configured (set AI_API_KEY, GROQ_API_KEY, OPENROUTER_API_KEY or OPENAI_API_KEY)")
	}
	s.mu.Lock()
	if last, ok := s.cooldown[body.UserID]; ok &&
		time.Since(last) < 2*time.Second {
		s.mu.Unlock()
		return nil, uds.NewHandlerError(uds.ErrBadRequest,
			"slow down — 2s between chatbot messages")
	}
	s.cooldown[body.UserID] = time.Now()
	s.mu.Unlock()

	history := s.loadHistory(body.ChatID)
	msgs := []message{{Role: "system", Content: "You are Ishita, a friendly music bot assistant. Answer briefly and helpfully."}}
	msgs = append(msgs, history...)
	msgs = append(msgs, message{Role: "user", Content: body.Text})

	payload, _ := json.Marshal(map[string]any{
		"model": s.model, "messages": msgs,
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"AI provider unreachable: "+err.Error())
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message message `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			fmt.Sprintf("AI provider returned HTTP %d (unreadable)", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK || len(out.Choices) == 0 {
		msg := fmt.Sprintf("AI provider returned HTTP %d", resp.StatusCode)
		if out.Error != nil && out.Error.Message != "" {
			msg += ": " + out.Error.Message
		}
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, msg)
	}
	reply := strings.TrimSpace(out.Choices[0].Message.Content)
	history = append(history,
		message{Role: "user", Content: body.Text},
		message{Role: "assistant", Content: reply})
	s.saveHistory(body.ChatID, history)
	return map[string]any{"text": reply, "model": s.model}, nil
}

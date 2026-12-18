package ml

// ml.* IPC handlers: thin proxy to ml-python with token
// resolution, seed-drop hydration, feedback outbox fallback and
// async listen_to (MlListenDone event completes it).

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"parlay/backend-go/internal/uds"
)

// Register wires every ml.* contract action exactly once.
func Register(s *uds.Server, b *Broker) {
	s.Register("ml.recommend", b.proxyEnriched)
	s.Register("ml.feedback", b.feedback)
	s.Register("ml.prefs", b.proxyToken)
	s.Register("ml.why", b.proxyToken)
	s.Register("ml.dossier", b.proxyToken)
	s.Register("ml.feel_like", b.proxyEnriched)
	s.Register("ml.listen_to", b.listenTo)
	s.Register("ml.status", b.status)
	s.Register("ml.digest", b.proxy)
	s.Register("ml.journal", b.proxy)
	s.Register("ml.resolve", b.resolve)
}

func payloadMap(req uds.Request) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(req.Payload, &m)
	if m == nil {
		m = map[string]any{}
	}
	if req.HasUserID {
		m["user_id"] = req.UserID
	}
	if req.HasChatID {
		m["chat_id"] = req.ChatID
	}
	return m
}

func (b *Broker) call(ctx context.Context, action string, payload map[string]any) (any, error) {
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	raw, err := b.Call(callCtx, action, payload)
	if err != nil {
		return nil, err
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, "invalid ML response")
	}
	return out, nil
}

func (b *Broker) proxy(ctx context.Context, req uds.Request) (any, error) {
	return b.call(ctx, req.Action, payloadMap(req))
}

// proxyEnriched: recommend/feel_like items get tokens + hydration.
func (b *Broker) proxyEnriched(ctx context.Context, req uds.Request) (any, error) {
	payload := payloadMap(req)
	out, err := b.call(ctx, req.Action, payload)
	if err != nil {
		return nil, err
	}
	if m, ok := out.(map[string]any); ok {
		m["user_id"] = payload["user_id"]
		m["chat_id"] = payload["chat_id"]
		if err := b.enrichItems(m); err != nil {
			return nil, uds.NewHandlerError(uds.ErrInternal, "could not store recommendation controls")
		}
	}
	return out, nil
}

// proxyToken resolves a rec token to track_id/session_id first.
func (b *Broker) proxyToken(ctx context.Context, req uds.Request) (any, error) {
	payload := payloadMap(req)
	if err := b.applyToken(payload); err != nil {
		return nil, err
	}
	return b.call(ctx, req.Action, payload)
}

func (b *Broker) applyToken(payload map[string]any) error {
	token, _ := payload["token"].(string)
	if token == "" {
		return nil
	}
	if item, ok := b.resolveToken(token, payload); ok {
		if id, _ := item.Track["id"].(string); id != "" {
			payload["track_id"] = id
		}
		if item.SessionID != "" {
			payload["session_id"] = item.SessionID
		}
		return nil
	}
	return uds.NewHandlerError(uds.ErrNotFound, "unknown or expired recommendation")
}

func (b *Broker) feedback(ctx context.Context, req uds.Request) (any, error) {
	payload := payloadMap(req)
	if err := b.applyToken(payload); err != nil {
		return nil, err
	}
	trackID, _ := payload["track_id"].(string)
	signal := numericID(payload["signal"])
	if numericID(payload["user_id"]) == 0 || (signal != 1 && signal != -1) || strings.TrimSpace(trackID) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "user, track and +1/-1 signal required")
	}
	if eventID, _ := payload["event_id"].(string); strings.TrimSpace(eventID) == "" {
		payload["event_id"] = newEventID()
	}
	out, err := b.call(ctx, "ml.feedback", payload)
	if err != nil {
		// A button tap must not be lost because ML is restarting:
		// queue the shared feedback event in the outbox.
		if he, ok := err.(*uds.HandlerError); ok && he.Code == uds.ErrEngineUnavailable {
			if err := b.enqueue("ml.feedback", payload); err != nil {
				return nil, uds.NewHandlerError(uds.ErrInternal, "feedback could not be saved")
			}
			return map[string]any{"status": "queued",
				"event_id": payload["event_id"]}, nil
		}
		return nil, err
	}
	return out, nil
}

func (b *Broker) listenTo(ctx context.Context, req uds.Request) (any, error) {
	payload := payloadMap(req)
	// Fail fast when ML is down; otherwise accept and let the
	// MlListenDone event carry the result (listening takes minutes,
	// far past the IPC deadline).
	if _, err := b.Call(ctx, "ml.ping", map[string]any{}); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable, "ML is closing")
	}
	b.workers.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.workers.Done()
		callCtx, cancel := context.WithTimeout(b.ctx, 10*time.Minute)
		defer cancel()
		if _, err := b.Call(callCtx, "ml.listen_to", payload); err != nil {
			if b.ctx.Err() != nil {
				return
			}
			chatID := numericID(payload["chat_id"])
			b.server.Emit("MlListenDone", chatID, map[string]any{
				"user_id": payload["user_id"], "chat_id": chatID,
				"ok": false, "error": err.Error(),
			})
		}
	}()
	return map[string]any{"status": "accepted"}, nil
}

func (b *Broker) status(ctx context.Context, req uds.Request) (any, error) {
	out := map[string]any{
		"connected":       b.Connected(),
		"outbox_depth":    b.st.MlOutboxDepth(),
		"outbox_rejected": b.st.MlRejectedDepth(),
		"socket":          b.socketPath,
	}
	if raw, err := b.Call(ctx, "ml.status", map[string]any{}); err == nil {
		var mlStatus any
		_ = json.Unmarshal(raw, &mlStatus)
		out["ml"] = mlStatus
		out["connected"] = true
	} else {
		out["connected"] = false
	}
	return out, nil
}

func (b *Broker) resolve(ctx context.Context, req uds.Request) (any, error) {
	payload := payloadMap(req)
	token, _ := payload["token"].(string)
	item, ok := b.resolveToken(token, payload)
	if !ok {
		return nil, uds.NewHandlerError(uds.ErrNotFound, "unknown or expired rec token")
	}
	return map[string]any{"track": item.Track, "session_id": item.SessionID,
		"why_text": item.WhyText}, nil
}

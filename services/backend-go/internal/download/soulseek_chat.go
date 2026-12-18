package download

// Soulseek PM /chat forwarding (TODO1 group C; deepE E30, source:
// music-bot flows/soulseek_chat.py). Opt-in per user, DM only
// (the core enforces private chat + sudo/owner gate; the backend
// records subscribers), history-primed on enable so old PMs never
// flood, poll loop forwards unseen incoming PMs as SoulseekPM
// events, reply-to-forwarded-message sends a PM back through the
// reply_map the core records on delivery.
//
// State (subscribers / seen_ids / reply_map) persists in the
// store KV bucket soulseek_chat, bounded (2000 seen, 1000 reply
// entries) exactly like the source. Seen is marked only when the
// core is connected to receive the event — a disconnected core
// must not silently swallow PMs.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/app"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

const (
	chatMaxSeen    = 2000
	chatMaxReplies = 1000
)

type chatState struct {
	Subscribers []int64           `json:"subscribers"`
	SeenIDs     []string          `json:"seen_ids"`
	ReplyMap    map[string]string `json:"reply_map"` // "<user_id>:<tg_message_id>" -> soulseek username
}

type soulseekChat struct {
	deps *app.Deps
	mu   sync.Mutex
}

func newSoulseekChat(deps *app.Deps) *soulseekChat {
	return &soulseekChat{deps: deps}
}

func (c *soulseekChat) resolver() *resolver.SoulseekResolver {
	if c.deps == nil || c.deps.Registry == nil {
		return nil
	}
	return c.deps.Registry.Soulseek()
}

func (c *soulseekChat) load() chatState {
	st := chatState{ReplyMap: map[string]string{}}
	if c.deps == nil || c.deps.Store == nil {
		return st
	}
	raw, found, err := c.deps.Store.KVGet(store.BucketSoulseekChat, "state")
	if err != nil || !found {
		return st
	}
	_ = json.Unmarshal(raw, &st)
	if st.ReplyMap == nil {
		st.ReplyMap = map[string]string{}
	}
	return st
}

func (c *soulseekChat) save(st chatState) {
	// Bounded structures, trimmed before writing (source shape).
	seen := map[string]bool{}
	var deduped []string
	for _, id := range st.SeenIDs {
		if !seen[id] {
			seen[id] = true
			deduped = append(deduped, id)
		}
	}
	if len(deduped) > chatMaxSeen {
		deduped = deduped[len(deduped)-chatMaxSeen:]
	}
	st.SeenIDs = deduped
	if len(st.ReplyMap) > chatMaxReplies {
		keys := make([]string, 0, len(st.ReplyMap))
		for k := range st.ReplyMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[:len(keys)-chatMaxReplies] {
			delete(st.ReplyMap, k)
		}
	}
	sort.Slice(st.Subscribers, func(i, j int) bool { return st.Subscribers[i] < st.Subscribers[j] })
	if c.deps == nil || c.deps.Store == nil {
		return
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := c.deps.Store.KVPut(store.BucketSoulseekChat, "state", raw); err != nil {
		log.Printf("download: soulseek chat state save failed: %v", err)
	}
}

func chatMessageKey(username string, msg resolver.SoulseekMessage) string {
	if msg.ID != "" {
		return username + ":" + msg.ID
	}
	return username + ":" + msg.Timestamp + ":" + msg.Message
}

// seedSeen records existing incoming PMs so enabling forwarding
// never floods old history (source _seed_seen).
func (c *soulseekChat) seedSeen(ctx context.Context, st *chatState) {
	if len(st.SeenIDs) > 0 {
		return
	}
	r := c.resolver()
	if r == nil {
		return
	}
	convs, err := r.Conversations(ctx)
	if err != nil {
		log.Printf("download: soulseek chat seed skipped: %v", err)
		return
	}
	seen := map[string]bool{}
	for _, conv := range convs {
		for _, msg := range conv.Messages {
			if !strings.EqualFold(msg.Direction, "incoming") || strings.TrimSpace(msg.Message) == "" {
				continue
			}
			key := chatMessageKey(conv.Username, msg)
			if !seen[key] {
				seen[key] = true
				st.SeenIDs = append(st.SeenIDs, key)
			}
		}
	}
}

// handleChat implements soulseek.chat {user_id, op: on|off|status}.
// The core restricts /chat to private chat; subscribers are the
// opt-in list the poll loop forwards to.
func (c *soulseekChat) handleChat(ctx context.Context, req uds.Request) (any, error) {
	var body struct {
		UserID int64  `json:"user_id"`
		Op     string `json:"op"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	if body.UserID == 0 {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "user_id is required")
	}
	r := c.resolver()
	if r == nil || !r.SoulseekConfigured(ctx) {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"Soulseek provider is not configured (slskd unreachable)")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.load()
	subscribed := false
	for _, uid := range st.Subscribers {
		if uid == body.UserID {
			subscribed = true
		}
	}
	switch strings.ToLower(strings.TrimSpace(body.Op)) {
	case "on":
		if !subscribed {
			c.seedSeen(ctx, &st)
			st.Subscribers = append(st.Subscribers, body.UserID)
			c.save(st)
			subscribed = true
		}
	case "off":
		if subscribed {
			var kept []int64
			for _, uid := range st.Subscribers {
				if uid != body.UserID {
					kept = append(kept, uid)
				}
			}
			st.Subscribers = kept
			c.save(st)
			subscribed = false
		}
	case "", "status":
	default:
		return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("unknown op %q (want on|off|status)", body.Op))
	}
	return map[string]any{"subscribed": subscribed, "user_id": body.UserID}, nil
}

// handleDelivered records the Telegram message id the core sent a
// forwarded PM as, so a reply to it routes back to the peer.
func (c *soulseekChat) handleDelivered(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		UserID    int64  `json:"user_id"`
		MessageID int64  `json:"message_id"`
		Username  string `json:"username"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	if body.UserID == 0 || body.MessageID == 0 || body.Username == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "user_id, message_id and username are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.load()
	st.ReplyMap[fmt.Sprintf("%d:%d", body.UserID, body.MessageID)] = body.Username
	c.save(st)
	return map[string]any{"recorded": true}, nil
}

// handleReply implements soulseek.chat.reply {user_id,
// reply_to_message_id, text}: if the replied-to message is a
// forwarded Soulseek PM, send the text back to that peer.
// handled=false lets the core fall through to normal handling.
func (c *soulseekChat) handleReply(ctx context.Context, req uds.Request) (any, error) {
	var body struct {
		UserID           int64  `json:"user_id"`
		ReplyToMessageID int64  `json:"reply_to_message_id"`
		Text             string `json:"text"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	c.mu.Lock()
	st := c.load()
	username := st.ReplyMap[fmt.Sprintf("%d:%d", body.UserID, body.ReplyToMessageID)]
	c.mu.Unlock()
	if username == "" {
		return map[string]any{"handled": false}, nil
	}
	if strings.TrimSpace(body.Text) == "" {
		return map[string]any{"handled": true, "sent": false, "error": "Send text to reply."}, nil
	}
	r := c.resolver()
	if r == nil || !r.SoulseekConfigured(ctx) {
		return map[string]any{"handled": true, "sent": false,
			"error": "Soulseek provider is not configured."}, nil
	}
	if err := r.SendPrivateMessage(ctx, username, strings.TrimSpace(body.Text)); err != nil {
		return map[string]any{"handled": true, "sent": false, "username": username,
			"error": fmt.Sprintf("Failed to send to %s: %v", username, err)}, nil
	}
	return map[string]any{"handled": true, "sent": true, "username": username}, nil
}

// pollOnce forwards unseen incoming PMs to subscribers as
// SoulseekPM events. Returns the number forwarded.
func (c *soulseekChat) pollOnce(ctx context.Context) int {
	r := c.resolver()
	if r == nil {
		return 0
	}
	c.mu.Lock()
	st := c.load()
	recipients := append([]int64{}, st.Subscribers...)
	c.mu.Unlock()
	if len(recipients) == 0 {
		return 0
	}
	if c.deps.Server == nil || !c.deps.Server.Connected() {
		return 0 // never mark seen for an event nobody received
	}
	convs, err := r.Conversations(ctx)
	if err != nil {
		log.Printf("download: soulseek PM poll failed: %v", err)
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st = c.load()
	seen := map[string]bool{}
	for _, id := range st.SeenIDs {
		seen[id] = true
	}
	forwarded := 0
	dirty := false
	for _, conv := range convs {
		if conv.Username == "" {
			continue
		}
		for _, msg := range conv.Messages {
			if !strings.EqualFold(msg.Direction, "incoming") {
				continue
			}
			text := strings.TrimSpace(msg.Message)
			if text == "" {
				continue
			}
			key := chatMessageKey(conv.Username, msg)
			if seen[key] {
				continue
			}
			for _, uid := range recipients {
				c.deps.Server.Emit("SoulseekPM", uid, map[string]any{
					"user_id": uid, "username": conv.Username, "text": text,
				})
			}
			st.SeenIDs = append(st.SeenIDs, key)
			seen[key] = true
			forwarded++
			dirty = true
		}
	}
	if dirty {
		c.save(st)
	}
	return forwarded
}

func (c *soulseekChat) startPollLoop(ctx context.Context) {
	go func() {
		interval := time.Duration(resolver.SoulseekChatPollSecs()) * time.Second
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.pollOnce(ctx)
			}
		}
	}()
}

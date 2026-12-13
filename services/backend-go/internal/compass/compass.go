// Package compass is the backend broker for Compass (Parlay's
// NumPy BPR recommender, now a worker inside services/ml-python/)
// plus membership audit and VC activity intake (unification
// step 5, DESIGN-UNIFY §2.4/§6.4/§8).
//
// Shape: core-cpp <-> backend (this broker, compass.* /
// membership.* / activity.* IPC) <-> ml-python (compass.* on
// data/parlay-ml.sock). Core never talks to ML; ML holds no
// Telegram token. Recommendation delivery is the ONE push surface
// shared with Parlay-ML: ML emits CompassDelivery, the broker
// mints owner-bound +/- callback tokens and emits the event to
// core, core DMs the rich card and answers compass.delivery_result,
// the broker forwards the verdict to ML (blocked disables the
// user, Parlay companion-bot semantics).
//
// Feedback is one shared stream: every accepted feedback/play
// event is appended to the bbolt feedback_outbox (store package)
// after Compass accepts it, so Parlay-ML (step 6) consumes exactly
// the events Compass trained on — no double-push, no divergent
// feedback. Ordering is forward-then-append so a down ML service
// leaves nothing half-recorded and a re-tap can retry cleanly.
package compass

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/pushgate"
	"parlay/backend-go/internal/resolver"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// Broker owns the compass/membership/activity IPC actions.
type Broker struct {
	store  *store.Store
	server *uds.Server
	ml     MLClient
	now    func() time.Time
	// gate is the shared recommendation-push cooldown (step 7),
	// arbitrated with ML RecReady in the ml broker.
	gate *pushgate.Gate
}

// NewBroker builds a broker over the shared store, the core UDS
// server (delivery events out), and an ml-python client.
func NewBroker(st *store.Store, srv *uds.Server, ml MLClient) *Broker {
	return &Broker{store: st, server: srv, ml: ml, now: time.Now, gate: pushgate.Shared()}
}

var (
	sharedMu sync.Mutex
	shared   = map[*store.Store]*Broker{}
)

// Shared returns the one broker for a store, constructing it
// (and its ml-python client) on first use. handlers uses it for
// play-event ingestion; Register uses it for the IPC actions —
// both must be the same instance so delivery events and play
// events share one ml connection.
//
// The signature takes store/server/dataDir instead of *app.Deps
// (the other packages' Register shape) on purpose: app imports
// voice, whose cgo binding needs the ntgcalls headers/lib, and
// the broker must stay buildable and testable without them.
func Shared(st *store.Store, srv *uds.Server, dataDir string) *Broker {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if b, ok := shared[st]; ok {
		return b
	}
	sock := os.Getenv("PARLAY_ML_SOCK")
	if sock == "" {
		sock = filepath.Join(dataDir, "parlay-ml.sock")
	}
	b := NewBroker(st, srv, NewUDSClient(sock))
	shared[st] = b
	return b
}

// SharedWithClient is Shared over a caller-owned ml client: the
// step-6 ml broker, so compass.* and ml.* share the ONE backend
// connection to ml-python (its socket accepts a single client).
// Startup-only: if a broker already exists over another client its
// transport is swapped (no calls are in flight during wiring).
func SharedWithClient(st *store.Store, srv *uds.Server, client MLClient) *Broker {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if b, ok := shared[st]; ok {
		b.ml = client
		if srv != nil {
			b.server = srv
		}
		return b
	}
	b := NewBroker(st, srv, client)
	shared[st] = b
	return b
}

// RegisterWithClient is Register over the shared step-6 ml broker
// connection (production path since the step 6 merge).
func RegisterWithClient(s *uds.Server, st *store.Store, client MLClient) {
	register(s, SharedWithClient(st, s, client))
}

// Register wires compass.* / membership.* / activity.* onto the
// server and installs the ML delivery-event handler. Standalone
// form (own ml connection) kept for tests / ML-disabled wiring;
// production uses RegisterWithClient.
func Register(s *uds.Server, st *store.Store, dataDir string) {
	register(s, Shared(st, s, dataDir))
}

func register(s *uds.Server, b *Broker) {
	b.ml.SetEventHandler(b.onMLEvent)
	for action, fn := range map[string]uds.Handler{
		"compass.prefs":           b.prefs,
		"compass.status":          b.status,
		"compass.suggestions":     b.suggestions,
		"compass.feedback":        b.feedback,
		"compass.reset":           b.reset,
		"compass.delete":          b.deleteUser,
		"compass.consent":         b.consent,
		"compass.event":           b.event,
		"compass.delivery_result": b.deliveryResult,
		"membership.event":        b.membershipEvent,
		"membership.list":         b.membershipList,
		"activity.update":         b.activityUpdate,
		"activity.get":            b.activityGet,
		"activity.list":           b.activityList,
		"activity.transport":      b.activityTransport,
		"activity.reset":          b.activityReset,
	} {
		s.Register(action, fn)
	}
}

// --- helpers ----------------------------------------------------------

func badRequest(format string, args ...any) error {
	return uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf(format, args...))
}

func decode(req uds.Request, dst any) error {
	if len(req.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(req.Payload, dst); err != nil {
		return badRequest("unparsable payload: %v", err)
	}
	return nil
}

func userIDOf(req uds.Request, payloadUserID int64) int64 {
	if req.HasUserID && req.UserID != 0 {
		return req.UserID
	}
	return payloadUserID
}

// callML forwards one action to ml-python, mapping its error codes
// onto the contract codes (bad_request/not_found pass through;
// anything else — dial failure, timeout, internal — is an honest
// engine_unavailable naming Compass, never a silent empty result).
func (b *Broker) callML(ctx context.Context, action string, payload any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := b.ml.Call(ctx, action, payload)
	if err == nil {
		return data, nil
	}
	var mle *mlError
	if errors.As(err, &mle) {
		switch mle.Code {
		case "bad_request":
			return nil, uds.NewHandlerError(uds.ErrBadRequest, mle.Message)
		case "not_found":
			return nil, uds.NewHandlerError(uds.ErrNotFound, mle.Message)
		}
	}
	// Shared step-6 ml broker wraps ML errors as HandlerError.
	var he *uds.HandlerError
	if errors.As(err, &he) &&
		(he.Code == uds.ErrBadRequest || he.Code == uds.ErrNotFound) {
		return nil, he
	}
	return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
		"Compass (ml-python) unavailable: "+err.Error())
}

func mintToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand failure is effectively impossible; fall back
		// to a time-based token rather than minting a guessable one
		// silently — and log it.
		log.Printf("compass: crypto/rand failed (%v); token from clock", err)
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

// Item is one recommendation as core renders it: the Compass item
// plus the owner-bound +/- callback tokens the broker minted.
type Item struct {
	ID           string  `json:"id"`
	Title        string  `json:"title"`
	Artist       string  `json:"artist,omitempty"`
	Duration     string  `json:"duration,omitempty"`
	SourceURL    string  `json:"source_url"`
	Score        float64 `json:"score"`
	Reason       string  `json:"reason"`
	ModelVersion string  `json:"model_version"`
	PlusToken    string  `json:"plus_token,omitempty"`
	MinusToken   string  `json:"minus_token,omitempty"`
}

// withFeedbackTokens mints the +/- owner-bound tokens for items
// (Parlay bot._send_items: one compass_feedback callback per sign).
func (b *Broker) withFeedbackTokens(userID int64, items []Item) ([]Item, error) {
	out := make([]Item, 0, len(items))
	for _, item := range items {
		for _, sign := range []struct {
			positive bool
			dst      *string
		}{{false, &item.MinusToken}, {true, &item.PlusToken}} {
			token := mintToken()
			payload, _ := json.Marshal(map[string]any{
				"track_id": item.ID, "positive": sign.positive,
			})
			err := b.store.PutCompassCallback(store.CompassCallback{
				Token: token, OwnerID: userID,
				Kind: "compass_feedback", Payload: payload,
			})
			if err != nil {
				return nil, err
			}
			*sign.dst = token
		}
		out = append(out, item)
	}
	return out, nil
}

func decodeItems(data json.RawMessage) ([]Item, error) {
	var resp struct {
		Items []Item `json:"items"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("compass: undecodable recommend response: %w", err)
	}
	if resp.Items == nil {
		resp.Items = []Item{}
	}
	return resp.Items, nil
}

// appendOutbox records one accepted event on the shared stream.
func (b *Broker) appendOutbox(userID int64, trackID, eventType, eventID string, contextJSON json.RawMessage) {
	if len(contextJSON) == 0 {
		contextJSON = json.RawMessage("{}")
	}
	_, err := b.store.AppendFeedbackEvent(store.FeedbackEvent{
		EventID: eventID, UserID: userID, TrackID: trackID,
		EventType: eventType, Context: contextJSON,
		CreatedAt: b.now().Unix(),
	})
	if err != nil {
		// The event already landed in Compass; a failed outbox
		// append must be loud (Parlay-ML would miss it) but must
		// not fail the user's tap after the fact.
		log.Printf("compass: feedback outbox append failed for %s: %v", eventID, err)
	}
}

// --- compass.* actions -------------------------------------------------

// prefs implements /compass on|off|count plus the gateway
// preferences form (op=set). Parlay semantics preserved exactly:
// on requires a private chat and prior /start consent; on/off
// reset count/quiet/timezone to defaults (set_preferences called
// with defaults); count enables with that count and checks
// neither private nor consent.
func (b *Broker) prefs(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID     int64  `json:"user_id"`
		Op         string `json:"op"` // on|off|count|set
		Count      *int   `json:"count"`
		Enabled    *bool  `json:"enabled"`
		QuietStart *int   `json:"quiet_start"`
		QuietEnd   *int   `json:"quiet_end"`
		Timezone   string `json:"timezone"`
		IsPrivate  bool   `json:"is_private"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	body := map[string]any{
		"user_id": fmt.Sprint(userID), "count": 10, "timezone": "UTC",
	}
	switch p.Op {
	case "on":
		if !p.IsPrivate {
			return nil, badRequest("Send /compass on in a private chat with the bot.")
		}
		eligible, err := b.store.CompassConsent(userID)
		if err != nil {
			return nil, err
		}
		if !eligible {
			return nil, badRequest("Send /start in this private chat first.")
		}
		body["enabled"] = true
	case "off":
		body["enabled"] = false
	case "count":
		if p.Count == nil || *p.Count < 1 || *p.Count > 10 {
			return nil, badRequest("Compass count must be from 1 to 10.")
		}
		body["enabled"] = true
		body["count"] = *p.Count
	case "set":
		if p.Enabled == nil {
			return nil, badRequest("enabled is required for op=set")
		}
		body["enabled"] = *p.Enabled
		if p.Count != nil {
			body["count"] = *p.Count
		}
		if p.QuietStart != nil {
			body["quiet_start"] = *p.QuietStart
		}
		if p.QuietEnd != nil {
			body["quiet_end"] = *p.QuietEnd
		}
		if p.Timezone != "" {
			body["timezone"] = p.Timezone
		}
	default:
		return nil, badRequest("op must be on|off|count|set")
	}
	data, err := b.callML(ctx, "compass.prefs.set", body)
	if err != nil {
		return nil, err
	}
	var resp map[string]any
	_ = json.Unmarshal(data, &resp)
	resp["op"] = p.Op
	return resp, nil
}

func (b *Broker) status(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID int64 `json:"user_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	body := map[string]any{}
	if userID != 0 {
		body["user_id"] = fmt.Sprint(userID)
	}
	data, err := b.callML(ctx, "compass.status", body)
	if err != nil {
		return nil, err
	}
	var resp map[string]any
	_ = json.Unmarshal(data, &resp)
	if userID != 0 {
		eligible, err := b.store.CompassConsent(userID)
		if err == nil {
			resp["consent"] = eligible
		}
	}
	return resp, nil
}

// suggestions is /compass suggestions: recommend (which exposes)
// plus minted +/- tokens for the rich card.
func (b *Broker) suggestions(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID int64 `json:"user_id"`
		Limit  int   `json:"limit"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	limit := p.Limit
	if limit == 0 {
		limit = 10
	}
	data, err := b.callML(ctx, "compass.recommend", map[string]any{
		"user_id": fmt.Sprint(userID), "limit": limit,
	})
	if err != nil {
		return nil, err
	}
	items, err := decodeItems(data)
	if err != nil {
		return nil, err
	}
	items, err = b.withFeedbackTokens(userID, items)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

// feedback is the +/- tap (token form, owner-bound and idempotent
// like Parlay's bot callbacks) or the gateway form
// (track_id/positive/event_id supplied directly).
func (b *Broker) feedback(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID   int64  `json:"user_id"`
		Token    string `json:"token"`
		TrackID  string `json:"track_id"`
		Positive *bool  `json:"positive"`
		EventID  string `json:"event_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	trackID, eventID := p.TrackID, p.EventID
	positive := false
	if p.Positive != nil {
		positive = *p.Positive
	}
	if p.Token != "" {
		cb, found, err := b.store.GetCompassCallback(p.Token)
		if err != nil {
			return nil, err
		}
		if !found || cb.Kind != "compass_feedback" {
			return nil, uds.NewHandlerError(uds.ErrNotFound, "This action expired.")
		}
		if cb.OwnerID != userID {
			return nil, uds.NewHandlerError(uds.ErrUnauthorized,
				"This action belongs to another user.")
		}
		if len(cb.Result) > 0 {
			var cached map[string]any
			_ = json.Unmarshal(cb.Result, &cached)
			return cached, nil
		}
		var payload struct {
			TrackID  string `json:"track_id"`
			Positive bool   `json:"positive"`
		}
		if err := json.Unmarshal(cb.Payload, &payload); err != nil {
			return nil, err
		}
		trackID, positive = payload.TrackID, payload.Positive
		eventID = "bot:" + p.Token
	}
	if trackID == "" || eventID == "" {
		return nil, badRequest("token, or track_id+positive+event_id, is required")
	}
	data, err := b.callML(ctx, "compass.feedback", map[string]any{
		"user_id": fmt.Sprint(userID), "track_id": trackID,
		"positive": positive, "event_id": eventID,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Accepted bool `json:"accepted"`
	}
	_ = json.Unmarshal(data, &resp)
	eventType := "dislike"
	if positive {
		eventType = "positive"
	}
	b.appendOutbox(userID, trackID, eventType, eventID,
		json.RawMessage(`{"source":"recommendation_feedback"}`))
	out := map[string]any{"accepted": resp.Accepted}
	if p.Token != "" {
		raw, _ := json.Marshal(out)
		if _, err := b.store.SaveCompassCallbackResult(p.Token, raw); err != nil {
			log.Printf("compass: save callback result failed: %v", err)
		}
	}
	return out, nil
}

func (b *Broker) reset(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID int64 `json:"user_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	if _, err := b.callML(ctx, "compass.reset",
		map[string]any{"user_id": fmt.Sprint(userID)}); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

// deleteUser is /compass delete: ML deletes + retrains + purges
// artifacts; the broker drops consent and live callback tokens so
// no +/- button or delivery consent survives the deletion.
func (b *Broker) deleteUser(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID int64 `json:"user_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	if _, err := b.callML(ctx, "compass.delete",
		map[string]any{"user_id": fmt.Sprint(userID)}); err != nil {
		return nil, err
	}
	if err := b.store.DeleteCompassConsent(userID); err != nil {
		return nil, err
	}
	if err := b.store.DeleteCompassCallbacksForUser(userID); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

// consent records private-delivery consent (core /start in DM).
func (b *Broker) consent(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID   int64 `json:"user_id"`
		Eligible bool  `json:"eligible"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 {
		return nil, badRequest("user_id is required")
	}
	if err := b.store.SetCompassConsent(userID, p.Eligible); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "eligible": p.Eligible}, nil
}

// event is the generic interaction intake (gateway/room actions):
// optional track ingest + one event, mirrored to the outbox.
func (b *Broker) event(ctx context.Context, req uds.Request) (any, error) {
	var p struct {
		UserID    int64           `json:"user_id"`
		TrackID   string          `json:"track_id"`
		EventType string          `json:"event_type"`
		EventID   string          `json:"event_id"`
		Context   json.RawMessage `json:"context"`
		Track     json.RawMessage `json:"track"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	userID := userIDOf(req, p.UserID)
	if userID == 0 || p.TrackID == "" || p.EventType == "" || p.EventID == "" {
		return nil, badRequest("user_id, track_id, event_type and event_id are required")
	}
	body := map[string]any{
		"user_id": fmt.Sprint(userID), "track_id": p.TrackID,
		"event_type": p.EventType, "event_id": p.EventID,
	}
	if len(p.Context) > 0 {
		body["context"] = p.Context
	}
	if len(p.Track) > 0 {
		body["track"] = p.Track
	}
	data, err := b.callML(ctx, "compass.event", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Accepted bool `json:"accepted"`
	}
	_ = json.Unmarshal(data, &resp)
	if resp.Accepted {
		b.appendOutbox(userID, p.TrackID, strings.ToLower(p.EventType),
			p.EventID, p.Context)
	}
	return map[string]any{"accepted": resp.Accepted}, nil
}

// RecordPlayAsync ingests one explicit play request (Parlay
// app._play_for_user: ingest track + "play" event for the
// requester). Fire-and-forget on its own goroutine: a down
// ml-python must never slow or fail playback, but the failure is
// logged, never silent.
func (b *Broker) RecordPlayAsync(userID, chatID int64, track model.Track) {
	if userID == 0 || track.ID == "" {
		return
	}
	if err := b.store.RecordLastPlay(userID, chatID, time.Now().Unix()); err != nil {
		log.Printf("compass: record last play for %d failed: %v", userID, err)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		trackID := track.ID
		if track.Source != "" {
			trackID = resolver.CacheKeyForTrack(track)
		}
		eventID := mintToken()
		contextJSON, _ := json.Marshal(map[string]any{
			"chat_id": chatID, "origin": "telegram_request",
		})
		_, err := b.callML(ctx, "compass.event", map[string]any{
			"user_id": fmt.Sprint(userID), "track_id": trackID,
			"event_type": "play", "event_id": eventID,
			"context": json.RawMessage(contextJSON),
			"track": map[string]any{
				"title": track.Title, "artist": track.Artist,
				"source_url": track.URL, "tags": []string{},
				"source": track.Source,
			},
		})
		if err != nil {
			log.Printf("compass: play event for user %d track %s not recorded: %v",
				userID, trackID, err)
			return
		}
		b.appendOutbox(userID, trackID, "play", eventID, contextJSON)
	}()
}

// onMLEvent handles CompassDelivery from ml-python: consent gate,
// token minting, emit to core. Runs on the ML read goroutine.
func (b *Broker) onMLEvent(event string, data json.RawMessage) {
	if event != "CompassDelivery" {
		log.Printf("compass: unknown ml event %q ignored", event)
		return
	}
	var delivery struct {
		DeliveryID string `json:"delivery_id"`
		UserID     string `json:"user_id"`
		Title      string `json:"title"`
		Items      []Item `json:"items"`
	}
	if err := json.Unmarshal(data, &delivery); err != nil {
		log.Printf("compass: undecodable CompassDelivery: %v", err)
		return
	}
	var userID int64
	if _, err := fmt.Sscan(delivery.UserID, &userID); err != nil || userID == 0 {
		log.Printf("compass: CompassDelivery with bad user_id %q", delivery.UserID)
		return
	}
	// Delivery rules (user order 2026-12-13): hourly picks only
	// if the user actually played recently (7 days), and only
	// while the Hourly Picks setting is on for their last-play
	// chat. DM is primary in core; no DM consent no longer
	// hard-blocks here, core falls back to tagging in the group.
	lastUnix, lastChat, played, err := b.store.LastPlay(userID)
	if err != nil {
		log.Printf("compass: last-play read failed for %d: %v", userID, err)
		return
	}
	if !played || time.Since(time.Unix(lastUnix, 0)) > 7*24*time.Hour {
		log.Printf("compass: hourly picks for %d skipped, no recent play", userID)
		b.forwardDeliveryResult(delivery.DeliveryID, true, false)
		return
	}
	if lastChat != 0 {
		if st, found, err := b.store.GetSettings(lastChat); err == nil && found && !st.HourlyPicksOn() {
			log.Printf("compass: hourly picks off for chat %d", lastChat)
			b.forwardDeliveryResult(delivery.DeliveryID, true, false)
			return
		}
	}
	if !b.gate.TryPush(userID, "compass") {
		// ML already pushed inside the shared cooldown (step 7).
		// Report ok/not-blocked so ML does not disable the user;
		// exposures were already recorded ML-side, next hour
		// re-ranks.
		log.Printf("compass: delivery for %d suppressed by shared push cooldown", userID)
		b.forwardDeliveryResult(delivery.DeliveryID, true, false)
		return
	}
	items, err := b.withFeedbackTokens(userID, delivery.Items)
	if err != nil {
		log.Printf("compass: mint delivery tokens failed: %v", err)
		return
	}
	if b.server == nil {
		log.Printf("compass: delivery for %d dropped, no core server", userID)
		return
	}
	chatID := b.deliveryChatID(userID)
	b.server.Emit("CompassDelivery", chatID, map[string]any{
		"chat_id": chatID, "user_id": userID,
		"delivery_id": delivery.DeliveryID,
		"title":       delivery.Title, "items": items,
	})
}

// deliveryChatID is the group fallback target when DM cannot be
// sent (user order 2026-12-13): last-play group first.
func (b *Broker) deliveryChatID(userID int64) int64 {
	// Fallback target only (DM is primary): group where user
	// last played, else active/most-recent group room.
	if _, lastChat, played, err := b.store.LastPlay(userID); err == nil && played && lastChat < 0 {
		return lastChat
	}
	ids, err := b.store.ListRoomIDs()
	if err != nil {
		return userID
	}
	var best int64
	var bestUpdated int64 = -1
	for _, id := range ids {
		if id >= 0 {
			continue // group chats only
		}
		room, found, err := b.store.GetRoom(id)
		if err != nil || !found {
			continue
		}
		if room.Playing {
			return id
		}
		if room.UpdatedAt > bestUpdated {
			best, bestUpdated = id, room.UpdatedAt
		}
	}
	if best != 0 {
		return best
	}
	return userID
}

func (b *Broker) forwardDeliveryResult(deliveryID string, ok, blocked bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := b.callML(ctx, "compass.delivery_result", map[string]any{
		"delivery_id": deliveryID, "ok": ok, "blocked": blocked,
	})
	if err != nil {
		log.Printf("compass: delivery_result %s not forwarded: %v", deliveryID, err)
		return false
	}
	return true
}

// deliveryResult is core's verdict after DMing the rich card.
func (b *Broker) deliveryResult(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		DeliveryID string `json:"delivery_id"`
		UserID     int64  `json:"user_id"`
		OK         bool   `json:"ok"`
		Blocked    bool   `json:"blocked"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.DeliveryID == "" {
		return nil, badRequest("delivery_id is required")
	}
	if p.Blocked && p.UserID != 0 {
		// Parlay bot.deliver: a failed private send clears consent.
		if err := b.store.SetCompassConsent(p.UserID, false); err != nil {
			log.Printf("compass: clear consent for %d failed: %v", p.UserID, err)
		}
	}
	forwarded := b.forwardDeliveryResult(p.DeliveryID, p.OK, p.Blocked)
	return map[string]any{"ok": true, "forwarded": forwarded}, nil
}

// --- membership.* -------------------------------------------------------

// membershipEvent appends one assistant/bot add-remove to the
// audit bucket (Parlay MembershipWatcher -> AuditLogStore +
// MembershipNotifier; core renders the owner rich card from the
// returned row, so the notifier runs through core with no Python
// token anywhere).
func (b *Broker) membershipEvent(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID int64  `json:"account_id"`
		Action    string `json:"action"`
		ChatID    int64  `json:"chat_id"`
		ChatTitle string `json:"chat_title"`
		AdderID   int64  `json:"adder_id"`
		AdderName string `json:"adder_name"`
		At        int64  `json:"at"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.Action != "added" && p.Action != "removed" {
		return nil, badRequest("action must be added|removed")
	}
	if p.ChatID == 0 {
		return nil, badRequest("chat_id is required")
	}
	row := store.MembershipAudit{
		AccountID: p.AccountID, Action: p.Action, ChatID: p.ChatID,
		ChatTitle: p.ChatTitle, At: p.At,
	}
	if row.At == 0 {
		row.At = b.now().Unix()
	}
	if p.Action == "added" {
		// A removal has no meaningful adder (Parlay removed()).
		row.AdderID, row.AdderName = p.AdderID, p.AdderName
	}
	seq, err := b.store.AppendMembershipAudit(row)
	if err != nil {
		return nil, err
	}
	row.Seq = seq
	return map[string]any{"audit": row}, nil
}

func (b *Broker) membershipList(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		Limit int `json:"limit"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	limit := p.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := b.store.ListMembershipAudit(limit)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []store.MembershipAudit{}
	}
	return map[string]any{"audit": rows}, nil
}

// --- activity.* ---------------------------------------------------------

// StatusText is Parlay ActivityTracker.status_text, verbatim.
func StatusText(row *store.VCActivity) string {
	if row == nil {
		return "No activity recorded for this chat."
	}
	call := map[string]string{
		"active":   "Voice chat active",
		"inactive": "No active voice chat",
		"unknown":  "Voice chat state unknown",
	}[row.CallState]
	if call == "" {
		call = "Voice chat state unknown"
	}
	member := map[string]string{
		"joined":  "account joined",
		"left":    "account not joined",
		"unknown": "account participation unknown",
	}[row.Membership]
	if member == "" {
		member = "account participation unknown"
	}
	transport := "media transport disconnected"
	if row.Transport {
		transport = "media transport connected"
	}
	return fmt.Sprintf("%s; %s; %s.", call, member, transport)
}

// activityUpdate merges a partial activity report (Parlay _save:
// supplied fields replace, absent fields keep the stored value)
// and computes the one-shot unavailable notification (Parlay
// _notify_once: notify only when the reason changes).
func (b *Broker) activityUpdate(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID         int64   `json:"account_id"`
		ChatID            int64   `json:"chat_id"`
		CallID            *int64  `json:"call_id"`
		AccessHash        *int64  `json:"access_hash"`
		CallState         *string `json:"call_state"`
		Membership        *string `json:"membership"`
		Transport         *bool   `json:"transport"`
		Version           *int64  `json:"version"`
		UnavailableReason *string `json:"unavailable_reason"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.ChatID == 0 {
		return nil, badRequest("chat_id is required")
	}
	row, found, err := b.store.GetVCActivity(p.AccountID, p.ChatID)
	if err != nil {
		return nil, err
	}
	previousReason := ""
	if found {
		previousReason = row.UnavailableReason
	} else {
		row = store.VCActivity{
			AccountID: p.AccountID, ChatID: p.ChatID,
			CallState: "unknown", Membership: "unknown",
		}
	}
	if p.CallID != nil {
		row.CallID = *p.CallID
	}
	if p.AccessHash != nil {
		row.AccessHash = *p.AccessHash
	}
	if p.CallState != nil {
		row.CallState = *p.CallState
	}
	if p.Membership != nil {
		row.Membership = *p.Membership
	}
	if p.Transport != nil {
		row.Transport = *p.Transport
	}
	if p.Version != nil {
		row.Version = *p.Version
		row.HasVersion = true
	}
	if p.UnavailableReason != nil {
		row.UnavailableReason = *p.UnavailableReason
	}
	row.UpdatedAt = b.now().Unix()
	if err := b.store.PutVCActivity(row); err != nil {
		return nil, err
	}
	notify := row.UnavailableReason != "" && row.UnavailableReason != previousReason
	return map[string]any{
		"activity": row, "status_text": StatusText(&row),
		"notify_unavailable": notify,
	}, nil
}

func (b *Broker) activityGet(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID int64 `json:"account_id"`
		ChatID    int64 `json:"chat_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.ChatID == 0 {
		// Envelope chat_id fallback (core /status in a group).
		if req.HasChatID {
			p.ChatID = req.ChatID
		}
	}
	if p.ChatID == 0 {
		return nil, badRequest("chat_id is required")
	}
	row, found, err := b.store.GetVCActivity(p.AccountID, p.ChatID)
	if err != nil {
		return nil, err
	}
	if !found {
		return map[string]any{
			"found": false, "status_text": StatusText(nil),
		}, nil
	}
	return map[string]any{
		"found": true, "activity": row, "status_text": StatusText(&row),
	}, nil
}

func (b *Broker) activityList(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID int64 `json:"account_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	rows, err := b.store.ListVCActivity(p.AccountID)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []store.VCActivity{}
	}
	return map[string]any{"activity": rows}, nil
}

// activityTransport is Parlay set_transport.
func (b *Broker) activityTransport(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID int64 `json:"account_id"`
		ChatID    int64 `json:"chat_id"`
		Connected bool  `json:"connected"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.ChatID == 0 {
		return nil, badRequest("chat_id is required")
	}
	connected := p.Connected
	return b.activityUpdate(context.Background(), uds.Request{
		Payload: mustJSON(map[string]any{
			"account_id": p.AccountID, "chat_id": p.ChatID,
			"transport": connected,
		}),
	})
}

// activityReset clears transport for an account (core start:
// connected state never survives a restart, Parlay start()).
func (b *Broker) activityReset(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		AccountID int64 `json:"account_id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if err := b.store.ClearVCActivityTransport(p.AccountID, b.now().Unix()); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

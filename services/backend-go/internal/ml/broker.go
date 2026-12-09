// Package ml is the backend-go broker to ml-python (unification
// step 6). Backend is the SOLE client of data/parlay-ml.sock (same
// length-prefixed JSON envelope as core<->backend IPC); core never
// talks to ML directly and ML holds no Telegram token — pushes
// arrive here as RecReady/CompanionMessage/MlListenDone event
// frames and are re-emitted to core for rich-card rendering.
//
// This broker is the ONE ml-python connection for the whole backend
// (step 6 merge): Compass runs in-process inside ml-python, so
// compass.* calls from internal/compass ride this same connection
// (Broker satisfies compass.MLClient) and CompassDelivery events
// route to the compass broker's handler instead of core. Two
// clients would fight over ml-python's single-connection socket.
//
// Playback interactions are recorded into the bbolt outbox first
// (durable, ordered) and drained at-least-once; ml-python dedups
// by event_id. ML down => ml.* answers engine_unavailable (feedback
// queues instead), playback is never blocked.
package ml

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/pushgate"
	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// Broker owns the ML connection, outbox flusher and ml.* handlers.
type Broker struct {
	socketPath string
	st         *store.Store
	server     *uds.Server

	mu      sync.Mutex
	conn    net.Conn
	pending map[int64]chan mlResponse
	nextID  atomic.Int64
	flushCh chan struct{}
	// compassHandler receives CompassDelivery events (set by
	// internal/compass via SetEventHandler); nil = emit to core
	// raw (compass broker not registered).
	compassHandler func(event string, data json.RawMessage)
	// gate is the shared recommendation-push cooldown (step 7):
	// RecReady and CompassDelivery arbitrate through one window.
	gate *pushgate.Gate
}

type mlResponse struct {
	ok   bool
	data json.RawMessage
	code string
	msg  string
}

// New builds a broker; Start launches the outbox flusher.
func New(socketPath string, st *store.Store, server *uds.Server) *Broker {
	return &Broker{socketPath: socketPath, st: st, server: server,
		pending: map[int64]chan mlResponse{}, flushCh: make(chan struct{}, 1),
		gate: pushgate.Shared()}
}

// Start drains the outbox now and every 5s (ML may come up later).
func (b *Broker) Start(ctx context.Context) {
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		b.Flush(ctx)
		b.FlushSharedFeedback(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				b.Flush(ctx)
				b.FlushSharedFeedback(ctx)
			case <-b.flushCh:
				b.Flush(ctx)
			}
		}
	}()
}

func (b *Broker) kick() {
	select {
	case b.flushCh <- struct{}{}:
	default:
	}
}

// SetEventHandler registers the CompassDelivery sink, satisfying
// compass.MLClient so the compass broker shares this connection.
func (b *Broker) SetEventHandler(fn func(event string, data json.RawMessage)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.compassHandler = fn
}

// Connected reports whether the ML socket is currently held.
func (b *Broker) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn != nil
}

func (b *Broker) ensureConn() (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		return b.conn, nil
	}
	conn, err := net.DialTimeout("unix", b.socketPath, 2*time.Second)
	if err != nil {
		return nil, err
	}
	b.conn = conn
	go b.readLoop(conn)
	return conn, nil
}

func (b *Broker) dropConn(conn net.Conn) {
	b.mu.Lock()
	if b.conn == conn {
		b.conn = nil
		for id, ch := range b.pending {
			ch <- mlResponse{code: "engine_unavailable", msg: "ml connection lost"}
			delete(b.pending, id)
		}
	}
	b.mu.Unlock()
	_ = conn.Close()
}

func (b *Broker) readLoop(conn net.Conn) {
	for {
		raw, err := uds.ReadFrame(conn)
		if err != nil {
			b.dropConn(conn)
			return
		}
		var frame struct {
			Type      string          `json:"type"`
			RequestID int64           `json:"request_id"`
			OK        bool            `json:"ok"`
			Data      json.RawMessage `json:"data"`
			Event     string          `json:"event"`
			ChatID    int64           `json:"chat_id"`
			Error     *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "response":
			b.mu.Lock()
			ch := b.pending[frame.RequestID]
			delete(b.pending, frame.RequestID)
			b.mu.Unlock()
			if ch != nil {
				r := mlResponse{ok: frame.OK, data: frame.Data}
				if frame.Error != nil {
					r.code, r.msg = frame.Error.Code, frame.Error.Message
				}
				ch <- r
			}
		case "event":
			b.onEvent(frame.Event, frame.ChatID, frame.Data)
		}
	}
}

// onEvent re-emits ML pushes to core, enriching RecReady items
// with callback tokens first.
func (b *Broker) onEvent(event string, chatID int64, data json.RawMessage) {
	if event == "CompassDelivery" {
		b.mu.Lock()
		handler := b.compassHandler
		b.mu.Unlock()
		if handler != nil {
			// Compass broker mints +/- tokens + consent-gates,
			// then emits to core itself.
			handler(event, data)
			return
		}
	}
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	if payload == nil {
		payload = map[string]any{}
	}
	if event == "RecReady" {
		// Single push surface (step 7): if Compass already pushed
		// to this user inside the cooldown window, suppress this
		// card instead of double-pushing. No ack protocol exists
		// for RecReady; the next hour re-ranks.
		if uid, ok := payload["user_id"].(float64); ok && uid != 0 &&
			!b.gate.TryPush(int64(uid), "ml") {
			log.Printf("ml: RecReady for %d suppressed by shared push cooldown", int64(uid))
			return
		}
		b.enrichItems(payload)
	}
	if cid, ok := payload["chat_id"].(float64); ok && cid != 0 {
		chatID = int64(cid)
	} else if uid, ok := payload["user_id"].(float64); ok && chatID == 0 {
		chatID = int64(uid)
		payload["chat_id"] = chatID
	}
	b.server.Emit(event, chatID, payload)
}

// Call sends one action to ml-python. Connection failure maps to
// engine_unavailable; ML error codes pass through.
func (b *Broker) Call(ctx context.Context, action string, payload any) (json.RawMessage, error) {
	conn, err := b.ensureConn()
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"ml-python unavailable: "+err.Error())
	}
	id := b.nextID.Add(1)
	ch := make(chan mlResponse, 1)
	b.mu.Lock()
	b.pending[id] = ch
	b.mu.Unlock()
	rawPayload, _ := json.Marshal(payload)
	frame, _ := json.Marshal(map[string]any{
		"type": "request", "request_id": id, "action": action,
		"deadline_ms": 25000, "payload": json.RawMessage(rawPayload),
	})
	b.mu.Lock()
	werr := uds.WriteFrame(conn, frame)
	b.mu.Unlock()
	if werr != nil {
		b.dropConn(conn)
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"ml-python write failed: "+werr.Error())
	}
	select {
	case r := <-ch:
		if !r.ok {
			code := uds.ErrorCode(r.code)
			if code == "" {
				code = uds.ErrInternal
			}
			return nil, uds.NewHandlerError(code, r.msg)
		}
		return r.data, nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return nil, uds.NewHandlerError(uds.ErrEngineUnavailable,
			"ml-python call timed out")
	}
}

// Flush drains the outbox in order, acking only after ML success.
func (b *Broker) Flush(ctx context.Context) {
	entries, err := b.st.PendingMl(200)
	if err != nil || len(entries) == 0 {
		return
	}
	var acked []string
	for _, e := range entries {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := b.Call(callCtx, e.Action, json.RawMessage(e.Payload))
		cancel()
		if err != nil {
			break // ML down or rejecting: keep order, retry later
		}
		acked = append(acked, e.EventID)
	}
	if len(acked) > 0 {
		if err := b.st.AckMl(acked); err != nil {
			log.Printf("ml: outbox ack: %v", err)
		}
	}
}

// --- interaction recording (handlers hook) ---------------------------

func newEventID() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// CanonicalTrackID is <source>:<id>; bare ids take the track source.
func CanonicalTrackID(t model.Track) string {
	id := t.ID
	for _, p := range []string{"yt:", "ytmusic:"} {
		if strings.HasPrefix(id, p) {
			return "youtube:" + strings.TrimPrefix(id, p)
		}
	}
	if strings.Contains(id, ":") {
		return id
	}
	src := t.Source
	if src == "" {
		src = "youtube"
	}
	return src + ":" + id
}

func isSeedID(id string) bool {
	return strings.HasPrefix(id, "owner_") || strings.HasPrefix(id, "preview:") ||
		strings.HasPrefix(id, "synthetic:") || strings.HasPrefix(id, "seed:")
}

func trackPayload(t model.Track) map[string]any {
	return map[string]any{
		"id": CanonicalTrackID(t), "source": t.Source, "title": t.Title,
		"artist": t.Artist, "duration_sec": t.DurationSec, "url": t.URL,
		"thumbnail": t.Thumbnail, "is_live": t.IsLive,
	}
}

func (b *Broker) enqueue(action string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := b.st.EnqueueMl(newEventID(), action, raw); err != nil {
		log.Printf("ml: outbox enqueue %s: %v", action, err)
		return
	}
	b.kick()
}

// RecordStarted queues catalog.upsert + TrackStarted.
func (b *Broker) RecordStarted(chatID int64, t model.Track, requestedBy int64, source string) {
	if isSeedID(CanonicalTrackID(t)) {
		return
	}
	b.enqueue("catalog.upsert", map[string]any{"tracks": []any{trackPayload(t)}})
	b.enqueue("interaction.record", map[string]any{"events": []any{map[string]any{
		"event_id": newEventID(), "kind": "TrackStarted", "chat_id": chatID,
		"requested_by": requestedBy, "track": trackPayload(t),
		"play_source": source, "started_at": time.Now().Unix(),
	}}})
}

// RecordAdvanced queues TrackAdvanced for the new front track.
func (b *Broker) RecordAdvanced(chatID int64, t model.Track, requestedBy int64, previousID string) {
	if isSeedID(CanonicalTrackID(t)) {
		return
	}
	b.enqueue("interaction.record", map[string]any{"events": []any{map[string]any{
		"event_id": newEventID(), "kind": "TrackAdvanced", "chat_id": chatID,
		"requested_by": requestedBy, "track": trackPayload(t),
		"previous_track_id": previousID, "started_at": time.Now().Unix(),
	}}})
}

// RecordEnded queues TrackEnded with completion inputs. Reason is
// natural|skip|stop|loop_replay|autoplay_pick|queue_remove|call_ended.
func (b *Broker) RecordEnded(chatID int64, t model.Track, requestedBy, positionSec int64, reason string) {
	if isSeedID(CanonicalTrackID(t)) {
		return
	}
	b.enqueue("interaction.record", map[string]any{"events": []any{map[string]any{
		"event_id": newEventID(), "kind": "TrackEnded", "chat_id": chatID,
		"requested_by": requestedBy, "track": trackPayload(t),
		"position_sec": positionSec, "duration_sec": t.DurationSec,
		"end_reason": reason,
	}}})
}

// --- rec tokens -------------------------------------------------------

type recItem struct {
	Track     map[string]any `json:"track"`
	SessionID string         `json:"session_id"`
	WhyText   string         `json:"why_text"`
	UserID    int64          `json:"user_id"`
	ChatID    int64          `json:"chat_id"`
	CreatedAt int64          `json:"created_at"`
}

func (b *Broker) mintToken(item map[string]any, sessionID string, userID, chatID int64) string {
	track, _ := item["track"].(map[string]any)
	seed := fmt.Sprintf("%s|%s|%d|%d", sessionID, track["id"], userID, time.Now().UnixNano())
	sum := sha256.Sum256([]byte(seed))
	token := hex.EncodeToString(sum[:])[:16]
	why, _ := item["why_text"].(string)
	raw, _ := json.Marshal(recItem{Track: track, SessionID: sessionID,
		WhyText: why, UserID: userID, ChatID: chatID, CreatedAt: time.Now().Unix()})
	_ = b.st.PutMlRec(token, raw)
	return token
}

func (b *Broker) resolveToken(token string) (*recItem, bool) {
	raw, ok := b.st.GetMlRec(token)
	if !ok {
		return nil, false
	}
	var item recItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, false
	}
	return &item, true
}

// enrichItems validates/hydrates rec items in-place: seed and
// non-playable rows dropped, youtube discovery rows get a watch
// URL, every survivor gets a callback token.
func (b *Broker) enrichItems(payload map[string]any) {
	items, _ := payload["items"].([]any)
	sessionID, _ := payload["session_id"].(string)
	userID := int64(0)
	if v, ok := payload["user_id"].(float64); ok {
		userID = int64(v)
	}
	chatID := int64(0)
	if v, ok := payload["chat_id"].(float64); ok {
		chatID = int64(v)
	}
	out := []any{}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		track, _ := item["track"].(map[string]any)
		id, _ := track["id"].(string)
		if id == "" || isSeedID(id) || !strings.Contains(id, ":") {
			continue
		}
		if url, _ := track["url"].(string); url == "" &&
			strings.HasPrefix(id, "youtube:") {
			track["url"] = "https://www.youtube.com/watch?v=" +
				strings.TrimPrefix(id, "youtube:")
		}
		item["token"] = b.mintToken(item, sessionID, userID, chatID)
		out = append(out, item)
	}
	payload["items"] = out
}

// --- shared feedback (Compass feedback_outbox -> Parlay-ML) --------
//
// One event stream, no double-count (step 6 merge decision): the
// compass broker appends every accepted compass feedback/play event
// to the bbolt feedback_outbox. Parlay-ML consumes that stream from
// a persisted cursor (ml_meta bucket) but ONLY the explicit +/-
// signals (positive/like -> +1, dislike/negative -> -1), forwarded
// as ml.feedback with the SAME event_id (ml-python dedups by
// event_id, so cursor replay after a crash is safe). Play/click/
// listen/skip rows are NOT replayed: playback already reaches ML
// exactly once via interaction.record (TrackStarted/Ended from the
// handlers hook, room actions via RecordRoomAction), and replaying
// the outbox play rows would double-count every play. Compass +/-
// taps never travel the ml.feedback IPC path, so forwarding them
// here is their single ML delivery.
func (b *Broker) FlushSharedFeedback(ctx context.Context) {
	cursor := b.st.MlFeedbackCursor()
	events, err := b.st.FeedbackEventsAfter(cursor, 200)
	if err != nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		signal := 0
		switch strings.ToLower(ev.EventType) {
		case "positive", "like":
			signal = 1
		case "dislike", "negative":
			signal = -1
		}
		if signal != 0 && ev.UserID != 0 && ev.TrackID != "" {
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := b.Call(callCtx, "ml.feedback", map[string]any{
				"user_id": ev.UserID, "track_id": ev.TrackID,
				"signal": signal, "event_id": ev.EventID,
				"source": "compass",
			})
			cancel()
			if err != nil {
				// ML down/rejecting: stop, keep cursor, retry
				// next tick in order.
				return
			}
		}
		cursor = ev.Seq
		if err := b.st.SetMlFeedbackCursor(cursor); err != nil {
			log.Printf("ml: shared-feedback cursor save: %v", err)
			return
		}
	}
}

// RecordRoomAction queues one listen-room action as an ML
// interaction (step 6 merge mapping, see cmd/backend OnAction):
// queue_add -> kind "RoomQueueAdd" (a click/request signal, logged
// by ml-python; the eventual play still arrives once via
// TrackStarted/Ended), force_play -> kind "RoomForcePlay". The
// compass side of the same tap is compass.event click/play; the
// two rankers each see the tap once, in their own vocabulary, with
// distinct event_ids (room eventID vs eventID+"-ml").
func (b *Broker) RecordRoomAction(userID int64, action, trackID, title, artist, sourceURL, eventID string) {
	kind := "RoomQueueAdd"
	if action == "force_play" {
		kind = "RoomForcePlay"
	}
	b.enqueue("interaction.record", map[string]any{"events": []any{map[string]any{
		"event_id": eventID + "-ml", "kind": kind,
		"requested_by": userID, "user_id": userID,
		"track_id": trackID, "play_source": "listenroom",
		"track": map[string]any{
			"id": trackID, "title": title, "artist": artist,
			"url": sourceURL, "source": "youtube",
		},
	}}})
}

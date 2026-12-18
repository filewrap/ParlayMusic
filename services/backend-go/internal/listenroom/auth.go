package listenroom

// Telegram Mini App auth + gateway state, ported from Parlay
// rooms/gateway.py: initData HMAC validation (official WebAppData
// key derivation, ≤300 s old), 900 s bearer sessions (SHA-256
// hashed at rest), one-time 30 s WS tickets, presence/movement
// anti-cheat, plus bot.py's opaque owner-bound callback tokens
// and DM consent. Sessions/tickets/callbacks/consent persist in
// bbolt buckets miniapp_sessions / ws_tickets /
// listenroom_callbacks / bot_dm_consent.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/store"
)

const (
	AuthMaxAge = 300 // seconds
	SessionTTL = 900
	TicketTTL  = 30
)

// InitData is the validated Mini App launch identity.
type InitData struct {
	User       User
	StartParam *string
}

// ValidateInitData validates Telegram initData with the official
// WebAppData key derivation (Parlay validate_init_data).
func ValidateInitData(initData, botToken string, now float64) (*InitData, error) {
	if botToken == "" {
		return nil, fmt.Errorf("bot_token must not be empty")
	}
	if len(initData) > 16384 {
		return nil, fmt.Errorf("invalid initData")
	}
	pairs, err := url.ParseQuery(initData)
	if err != nil {
		return nil, fmt.Errorf("invalid initData")
	}
	values := map[string]string{}
	for key, vs := range pairs {
		if len(vs) != 1 {
			return nil, fmt.Errorf("duplicate initData field")
		}
		values[key] = vs[0]
	}
	supplied, ok := values["hash"]
	if !ok || len(supplied) != 64 {
		return nil, fmt.Errorf("missing initData hash")
	}
	delete(values, "hash")
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+values[k])
	}
	secretMac := hmac.New(sha256.New, []byte("WebAppData"))
	secretMac.Write([]byte(botToken))
	mac := hmac.New(sha256.New, secretMac.Sum(nil))
	mac.Write([]byte(strings.Join(lines, "\n")))
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(supplied)), []byte(expected)) {
		return nil, fmt.Errorf("invalid initData signature")
	}
	authDate, err := strconv.ParseInt(values["auth_date"], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid auth_date")
	}
	if float64(authDate) < now-AuthMaxAge {
		return nil, fmt.Errorf("initData expired")
	}
	if float64(authDate) > now+30 {
		return nil, fmt.Errorf("initData is from the future")
	}
	var rawUser struct {
		ID        *int64 `json:"id"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Username  string `json:"username"`
		PhotoURL  string `json:"photo_url"`
	}
	if json.Unmarshal([]byte(values["user"]), &rawUser) != nil || rawUser.ID == nil {
		return nil, fmt.Errorf("invalid Telegram user")
	}
	first := strings.TrimSpace(rawUser.FirstName + " " + rawUser.LastName)
	if first == "" && rawUser.Username != "" {
		first = "@" + rawUser.Username
	}
	if first == "" {
		first = "Member"
	}
	out := &InitData{User: User{ID: *rawUser.ID, FirstName: truncate(first, 128), PhotoURL: truncate(rawUser.PhotoURL, 2000)}}
	if sp, ok := values["start_param"]; ok {
		out.StartParam = &sp
	}
	return out, nil
}

// --- sessions + tickets -------------------------------------------------

type sessionRecord struct {
	User      User    `json:"user"`
	ExpiresAt float64 `json:"expires_at"`
}

type ticketRecord struct {
	TokenHash string  `json:"token_hash"`
	RoomID    string  `json:"room_id"`
	ExpiresAt float64 `json:"expires_at"`
	UsedAt    float64 `json:"used_at,omitempty"`
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// CreateSession mints a 900 s bearer session for a validated user.
func (s *Service) CreateSession(user User) (token string, expiresAt float64, err error) {
	token = randomToken()
	expiresAt = s.nowF() + SessionTTL
	raw, _ := json.Marshal(sessionRecord{User: user, ExpiresAt: expiresAt})
	// Sweep expired sessions (Parlay auth handler).
	if all, lerr := s.st.KVList(store.BucketMiniAppSessions); lerr == nil {
		for key, v := range all {
			var rec sessionRecord
			if json.Unmarshal(v, &rec) == nil && rec.ExpiresAt <= s.nowF() {
				_ = s.st.KVDelete(store.BucketMiniAppSessions, key)
			}
		}
	}
	return token, expiresAt, s.st.KVPut(store.BucketMiniAppSessions, tokenHash(token), raw)
}

// Session resolves a bearer token; ok=false when missing/expired.
func (s *Service) Session(token string) (hash string, user User, expiresAt float64, ok bool) {
	if token == "" || len(token) > 256 {
		return "", User{}, 0, false
	}
	hash = tokenHash(token)
	raw, found, err := s.st.KVGet(store.BucketMiniAppSessions, hash)
	if err != nil || !found {
		return "", User{}, 0, false
	}
	var rec sessionRecord
	if json.Unmarshal(raw, &rec) != nil || rec.ExpiresAt <= s.nowF() {
		return "", User{}, 0, false
	}
	return hash, rec.User, rec.ExpiresAt, true
}

// SessionExpiry returns a session's expiry by hash (WS monitor:
// revocation/expiry closes 1008).
func (s *Service) SessionExpiry(hash string) float64 {
	raw, found, err := s.st.KVGet(store.BucketMiniAppSessions, hash)
	if err != nil || !found {
		return 0
	}
	var rec sessionRecord
	if json.Unmarshal(raw, &rec) != nil {
		return 0
	}
	return rec.ExpiresAt
}

// CreateTicket mints a one-time 30 s WS ticket bound to a session
// and room (caller checks snapshot access first, as Parlay does).
func (s *Service) CreateTicket(sessionHash, roomID string, sessionExpiry float64) (string, error) {
	now := s.nowF()
	if all, err := s.st.KVList(store.BucketWSTickets); err == nil {
		for key, v := range all {
			var rec ticketRecord
			if json.Unmarshal(v, &rec) == nil && (rec.ExpiresAt <= now || rec.UsedAt != 0) {
				_ = s.st.KVDelete(store.BucketWSTickets, key)
			}
		}
	}
	value := randomToken()
	raw, _ := json.Marshal(ticketRecord{
		TokenHash: sessionHash, RoomID: roomID,
		ExpiresAt: math.Min(now+TicketTTL, sessionExpiry),
	})
	return value, s.st.KVPut(store.BucketWSTickets, tokenHash(value), raw)
}

var ticketMu sync.Mutex

// ConsumeTicket validates and burns a WS ticket exactly once.
func (s *Service) ConsumeTicket(ticket, roomID string) (user User, sessionExpiry float64, sessionHash string, ok bool) {
	if ticket == "" || len(ticket) > 256 {
		return User{}, 0, "", false
	}
	ticketMu.Lock()
	defer ticketMu.Unlock()
	now := s.nowF()
	raw, found, err := s.st.KVGet(store.BucketWSTickets, tokenHash(ticket))
	if err != nil || !found {
		return User{}, 0, "", false
	}
	var rec ticketRecord
	if json.Unmarshal(raw, &rec) != nil {
		return User{}, 0, "", false
	}
	if rec.RoomID != roomID || rec.UsedAt != 0 || rec.ExpiresAt <= now {
		return User{}, 0, "", false
	}
	sraw, found, err := s.st.KVGet(store.BucketMiniAppSessions, rec.TokenHash)
	if err != nil || !found {
		return User{}, 0, "", false
	}
	var sess sessionRecord
	if json.Unmarshal(sraw, &sess) != nil || sess.ExpiresAt <= now {
		return User{}, 0, "", false
	}
	rec.UsedAt = now
	raw, _ = json.Marshal(rec)
	if s.st.KVPut(store.BucketWSTickets, tokenHash(ticket), raw) != nil {
		return User{}, 0, "", false
	}
	return sess.User, sess.ExpiresAt, rec.TokenHash, true
}

// --- presence / movement anti-cheat --------------------------------------

// Presence is one player's 3D position.
type Presence struct {
	UserID   int64   `json:"user_id"`
	X        float64 `json:"x"`
	Z        float64 `json:"z"`
	Rotation float64 `json:"rotation"`
}

type presenceEntry struct {
	Presence
	at  time.Time
	seq int64
}

// PresenceTracker holds per-room presence (in-memory, like Parlay:
// presence is lost on restart, rooms are not).
type PresenceTracker struct {
	mu    sync.Mutex
	rooms map[string]map[int64]*presenceEntry
}

// NewPresenceTracker builds an empty tracker.
func NewPresenceTracker() *PresenceTracker {
	return &PresenceTracker{rooms: map[string]map[int64]*presenceEntry{}}
}

// Join registers a player at the origin.
func (t *PresenceTracker) Join(roomID string, userID int64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rooms[roomID] == nil {
		t.rooms[roomID] = map[int64]*presenceEntry{}
	}
	t.rooms[roomID][userID] = &presenceEntry{Presence: Presence{UserID: userID}, at: now, seq: -1}
}

// Leave drops a player.
func (t *PresenceTracker) Leave(roomID string, userID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.rooms[roomID], userID)
}

// Players lists current presence for a room.
func (t *PresenceTracker) Players(roomID string) []Presence {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []Presence{}
	for _, e := range t.rooms[roomID] {
		out = append(out, e.Presence)
	}
	return out
}

// Move validates one movement frame (Parlay _accept_movement):
// ≥95 ms apart, finite, |x|,|z| ≤ 1000, |rotation| ≤ 4τ,
// seq strictly increasing when present, speed ≤ 25 units/s.
// Returns true when accepted (caller broadcasts presence).
func (t *PresenceTracker) Move(roomID string, userID int64, x, z, rotation float64, seq *int64, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.rooms[roomID][userID]
	if cur == nil {
		return false
	}
	if now.Sub(cur.at) < 95*time.Millisecond {
		return false
	}
	for _, v := range []float64{x, z, rotation} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	if math.Abs(x) > 1000 || math.Abs(z) > 1000 || math.Abs(rotation) > math.Pi*8 {
		return false
	}
	if seq != nil && *seq <= cur.seq {
		return false
	}
	elapsed := math.Max(now.Sub(cur.at).Seconds(), 0.1)
	if math.Hypot(x-cur.X, z-cur.Z)/elapsed > 25 {
		return false
	}
	cur.X, cur.Z, cur.Rotation, cur.at = x, z, rotation, now
	if seq != nil {
		cur.seq = *seq
	}
	return true
}

// --- companion callbacks + DM consent (bot.py _BotState) -----------------

// CallbackRecord is one opaque owner-bound callback token.
type CallbackRecord struct {
	OwnerID int64           `json:"owner_id"`
	Kind    string          `json:"kind"` // activate_room|control|compass_feedback|reentry
	Payload json.RawMessage `json:"payload"`
	Result  json.RawMessage `json:"result,omitempty"`
}

// CreateCallback stores a callback and returns its token;
// callback_data is "p:"+token (≤64 bytes).
func (s *Service) CreateCallback(ownerID int64, kind string, payload json.RawMessage) (string, error) {
	var b [12]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	raw, _ := json.Marshal(CallbackRecord{OwnerID: ownerID, Kind: kind, Payload: payload})
	return token, s.st.KVPut(store.BucketListenCallbacks, token, raw)
}

// GetCallback resolves a callback token.
func (s *Service) GetCallback(token string) (*CallbackRecord, bool) {
	raw, found, err := s.st.KVGet(store.BucketListenCallbacks, token)
	if err != nil || !found {
		return nil, false
	}
	var rec CallbackRecord
	if json.Unmarshal(raw, &rec) != nil {
		return nil, false
	}
	return &rec, true
}

var callbackMu sync.Mutex

// SaveCallbackResult records the result idempotently: the first
// result wins and is returned on every later call (inline room
// activation / re-entry approval replay safety).
func (s *Service) SaveCallbackResult(token string, result json.RawMessage) (json.RawMessage, error) {
	callbackMu.Lock()
	defer callbackMu.Unlock()
	rec, ok := s.GetCallback(token)
	if !ok {
		return nil, fmt.Errorf("listenroom: unknown callback token")
	}
	if len(rec.Result) > 0 {
		return rec.Result, nil
	}
	rec.Result = result
	raw, _ := json.Marshal(rec)
	if err := s.st.KVPut(store.BucketListenCallbacks, token, raw); err != nil {
		return nil, err
	}
	return result, nil
}

// SetDMConsent records private-delivery eligibility (/start).
func (s *Service) SetDMConsent(userID int64, eligible bool) error {
	raw, _ := json.Marshal(map[string]bool{"eligible": eligible})
	return s.st.KVPut(store.BucketDMConsent, strconv.FormatInt(userID, 10), raw)
}

// DMConsent reports private-delivery eligibility.
func (s *Service) DMConsent(userID int64) bool {
	raw, found, err := s.st.KVGet(store.BucketDMConsent, strconv.FormatInt(userID, 10))
	if err != nil || !found {
		return false
	}
	var v map[string]bool
	return json.Unmarshal(raw, &v) == nil && v["eligible"]
}

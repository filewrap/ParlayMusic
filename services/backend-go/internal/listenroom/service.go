// Package listenroom is the authoritative shared-listening-room
// state machine, ported whole from Parlay (Python)
// src/parlay/rooms/service.py (DESIGN-UNIFY §2.4/§3/§6, step 4).
// It is NOT internal/room (the per-chat VC queue): a listen room
// is a personal (expiring, invite/password, synchronized YouTube
// timeline) or group (bound to a Telegram group voice chat)
// room with revisioned, idempotent actions, roles
// (owner/moderator/participant), moderation + re-entry, and
// snapshot publication for the Mini App gateway.
//
// Persistence: bbolt buckets listenrooms + listenroom_actions
// (Parlay's rooms + room_actions SQLite tables). One mutex
// serializes all mutations — stronger than Parlay's per-room
// locks, and it makes action commit (room + idempotency record)
// atomic from every reader's point of view.
package listenroom

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"parlay/backend-go/internal/store"
)

// Track is the room track shape (Parlay web/lib/types.ts Track).
// Only HTTPS YouTube page URLs are supported, exactly as Parlay.
type Track struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	SourceURL string   `json:"source_url"`
	YouTubeID string   `json:"youtube_id,omitempty"`
	Duration  *float64 `json:"duration,omitempty"`
	Artist    string   `json:"artist,omitempty"`
	Thumbnail string   `json:"thumbnail,omitempty"`
}

// Member is one admitted room member.
type Member struct {
	UserID    int64  `json:"user_id"`
	FirstName string `json:"first_name"`
	PhotoURL  string `json:"photo_url,omitempty"`
	Role      string `json:"role"` // owner|moderator|participant
	Avatar    string `json:"avatar,omitempty"`
	Outfit    string `json:"outfit,omitempty"`
}

// Settings is the stored room settings; snapshots add
// PasswordRequired.
type Settings struct {
	Capacity  int    `json:"capacity"`
	OwnerLock bool   `json:"owner_lock"`
	QueueAll  bool   `json:"queue_all"`
	Theme     string `json:"theme"`
	TVSize    string `json:"tv_size"`
}

// SnapshotSettings is Settings as exposed to clients.
type SnapshotSettings struct {
	Settings
	PasswordRequired bool `json:"password_required"`
}

// Playback is the authoritative timeline anchor: position_seconds
// was true at server_time (unix seconds); clients extrapolate.
type Playback struct {
	Track           *Track  `json:"track"`
	Status          string  `json:"status"` // idle|playing|paused
	PositionSeconds float64 `json:"position_seconds"`
	ServerTime      float64 `json:"server_time"`
	Queue           []Track `json:"queue"`
}

// Permissions is the caller's computed room permissions.
type Permissions struct {
	ManageSettings bool `json:"manage_settings"`
	Queue          bool `json:"queue"`
	Control        bool `json:"control"`
	Moderate       bool `json:"moderate"`
	Close          bool `json:"close"`
}

// Snapshot is the client-visible room state (Parlay snapshot shape).
type Snapshot struct {
	ID             string           `json:"id"`
	Kind           string           `json:"kind"` // personal|group
	OwnerID        int64            `json:"owner_id"`
	ChatID         *int64           `json:"chat_id"`
	Revision       int64            `json:"revision"`
	State          string           `json:"state"` // active|recovering|ended
	ExpiresAt      *float64         `json:"expires_at"`
	Settings       SnapshotSettings `json:"settings"`
	Members        []Member         `json:"members"`
	PendingReentry []int64          `json:"pending_reentry"`
	Playback       Playback         `json:"playback"`
	Permissions    Permissions      `json:"permissions"`
}

// User is the authenticated Telegram user (initData or core IPC).
type User struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	PhotoURL  string `json:"photo_url,omitempty"`
}

// Error is a safe API error (Parlay RoomError): code + HTTP status
// + optional fresh snapshot (stale_revision).
type Error struct {
	Code     string
	Message  string
	Status   int
	Snapshot *Snapshot
}

func (e *Error) Error() string { return e.Message }

func roomErr(code, msg string, status int) *Error {
	if status == 0 {
		status = 400
	}
	return &Error{Code: code, Message: msg, Status: status}
}

// Verified carries core-verified group facts for one call. The
// core is the only Telegram talker, so when it invokes
// listenroom.* over IPC it has just checked membership/authority
// live via TDLib; the gateway path passes nil and the service
// falls back to hooks, then to the core-pushed membership cache
// (fail-closed when neither knows, like Parlay's None callback).
type Verified struct {
	Member    *bool
	Authority *bool
}

// Hooks are the service's outside-world seams (Parlay constructor
// callbacks). Any may be nil: search/playback then answer honest
// 501/503, membership checks fall back to the cache.
type Hooks struct {
	Search    func(ctx context.Context, query string) ([]Track, error)
	Playback  func(ctx context.Context, chatID int64, action string, track *Track, userID int64) (*Playback, error)
	Member    func(ctx context.Context, userID, chatID int64) bool
	Authority func(ctx context.Context, userID, chatID int64) bool
	OnReentry func(ownerID int64, roomID string, userID int64)
	OnAction  func(roomID string, userID int64, action string, track Track, eventID string)
}

type roomData struct {
	Settings        Settings `json:"settings"`
	PasswordHash    string   `json:"password_hash,omitempty"`
	Invited         []int64  `json:"invited"`
	Kicked          []int64  `json:"kicked"`
	PendingReentry  []int64  `json:"pending_reentry"`
	Members         []Member `json:"members"`
	Playback        Playback `json:"playback"`
	ExpiresOverride *float64 `json:"expires_override,omitempty"`
}

type roomRecord struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	OwnerID   int64    `json:"owner_id"`
	ChatID    *int64   `json:"chat_id,omitempty"`
	CallID    *int64   `json:"call_id,omitempty"`
	CreatedAt float64  `json:"created_at"`
	ExpiresAt *float64 `json:"expires_at,omitempty"`
	Revision  int64    `json:"revision"`
	State     string   `json:"state"`
	EndReason string   `json:"end_reason,omitempty"`
	Data      roomData `json:"data"`
}

type actionRecord struct {
	Digest   string          `json:"digest"`
	Snapshot json.RawMessage `json:"snapshot"`
	At       float64         `json:"at"`
}

// Event is one publication to subscribers (gateway WS).
type Event struct {
	Type     string    `json:"type"` // snapshot|disconnect
	Snapshot *Snapshot `json:"snapshot,omitempty"`
}

// Service is the room authority.
type Service struct {
	st    *store.Store
	hooks Hooks

	// PlaybackTimeout bounds a group playback confirmation call
	// (Parlay: 90 s).
	PlaybackTimeout time.Duration
	// Room link building (companion commands): t.me startapp when
	// BotUsername set, else MiniAppURL?room=.
	BotUsername string
	MiniAppURL  string

	mu        sync.Mutex
	listeners map[string]map[chan Event]struct{}
	now       func() time.Time
	stopCh    chan struct{}
	stopped   chan struct{}
}

// New builds the service over the shared bbolt store.
func New(st *store.Store, hooks Hooks) *Service {
	return &Service{
		st: st, hooks: hooks,
		PlaybackTimeout: 90 * time.Second,
		listeners:       map[string]map[chan Event]struct{}{},
		now:             time.Now,
	}
}

func (s *Service) nowF() float64 { return float64(s.now().UnixNano()) / 1e9 }

// Start runs the expiry sweep now and every 15 s (Parlay
// _expiry_loop). Stop ends it.
func (s *Service) Start() {
	s.ExpireDue()
	s.mu.Lock()
	if s.stopCh != nil {
		s.mu.Unlock()
		return
	}
	s.stopCh = make(chan struct{})
	s.stopped = make(chan struct{})
	stop, stopped := s.stopCh, s.stopped
	s.mu.Unlock()
	go func() {
		defer close(stopped)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.ExpireDue()
			}
		}
	}()
}

// Stop ends the expiry loop.
func (s *Service) Stop() {
	s.mu.Lock()
	stop, stopped := s.stopCh, s.stopped
	s.stopCh, s.stopped = nil, nil
	s.mu.Unlock()
	if stop != nil {
		close(stop)
		<-stopped
	}
}

// RoomURL builds the Mini App deep link for a room.
func (s *Service) RoomURL(roomID string) string {
	if s.BotUsername != "" {
		return "https://t.me/" + url.PathEscape(s.BotUsername) + "?startapp=" + url.QueryEscape(roomID)
	}
	if s.MiniAppURL != "" {
		return strings.TrimRight(s.MiniAppURL, "/") + "?room=" + url.QueryEscape(roomID)
	}
	return ""
}

// --- persistence -------------------------------------------------------

func (s *Service) save(rec *roomRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.st.KVPut(store.BucketListenRooms, rec.ID, raw)
}

func (s *Service) load(roomID string) (*roomRecord, error) {
	raw, found, err := s.st.KVGet(store.BucketListenRooms, roomID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, roomErr("room_not_found", "Room was not found", 404)
	}
	var rec roomRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("listenroom: corrupt room %s: %w", roomID, err)
	}
	return &rec, nil
}

func (s *Service) listRecords() ([]*roomRecord, error) {
	all, err := s.st.KVList(store.BucketListenRooms)
	if err != nil {
		return nil, err
	}
	out := make([]*roomRecord, 0, len(all))
	for _, raw := range all {
		var rec roomRecord
		if err := json.Unmarshal(raw, &rec); err == nil {
			r := rec
			out = append(out, &r)
		}
	}
	return out, nil
}

func newRoomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func newData(ownerID int64) roomData {
	return roomData{
		Settings: Settings{Capacity: 2, OwnerLock: true, QueueAll: false, Theme: "default", TVSize: "medium"},
		Invited:  []int64{}, Kicked: []int64{}, PendingReentry: []int64{},
		Members:  []Member{{UserID: ownerID, FirstName: "Owner", Role: "owner"}},
		Playback: Playback{Status: "idle", ServerTime: float64(time.Now().UnixNano()) / 1e9, Queue: []Track{}},
	}
}

// --- lifecycle ---------------------------------------------------------

// CreatePersonal creates a personal room (Parlay create_personal):
// duration 300..86400 s, optional single invitee (invite-only).
func (s *Service) CreatePersonal(ctx context.Context, ownerID int64, invitedID *int64, duration int) (*Snapshot, error) {
	if ownerID == 0 {
		return nil, roomErr("invalid_owner", "owner_id must be an integer", 400)
	}
	if duration < 300 || duration > 86400 {
		return nil, roomErr("invalid_duration", "duration must be from 300 to 86400 seconds", 400)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowF()
	exp := now + float64(duration)
	rec := &roomRecord{
		ID: newRoomID(), Kind: "personal", OwnerID: ownerID,
		CreatedAt: now, ExpiresAt: &exp, Revision: 1, State: "active",
		Data: newData(ownerID),
	}
	if invitedID != nil {
		rec.Data.Invited = []int64{*invitedID}
	}
	if err := s.save(rec); err != nil {
		return nil, err
	}
	return s.snapshotFor(ctx, rec, ownerID, nil), nil
}

// EnsureGroup returns the active group room for chatID/callID,
// ending a replaced call's room (Parlay ensure_group). Internal
// bot integration only; the gateway never exposes it.
func (s *Service) EnsureGroup(ctx context.Context, chatID, callID, ownerID int64, v *Verified) (*Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.listRecords()
	if err != nil {
		return nil, err
	}
	var rec *roomRecord
	for _, r := range recs {
		if r.Kind == "group" && r.ChatID != nil && *r.ChatID == chatID && r.State != "ended" {
			if r.CallID != nil && *r.CallID == callID {
				rec = r
			} else {
				r.State, r.EndReason = "ended", "call_replaced"
				r.Revision++
				if err := s.save(r); err != nil {
					return nil, err
				}
				s.publish(r.ID, s.snapshot(r, nil, false))
			}
			break
		}
	}
	if rec == nil {
		now := s.nowF()
		rec = &roomRecord{
			ID: newRoomID(), Kind: "group", OwnerID: ownerID,
			ChatID: &chatID, CallID: &callID, CreatedAt: now,
			Revision: 1, State: "active", Data: newData(ownerID),
		}
		rec.Data.Settings.Capacity = 15
		if err := s.save(rec); err != nil {
			return nil, err
		}
	}
	if err := s.checkActive(rec); err != nil {
		return nil, err
	}
	if !s.checkMember(ctx, ownerID, chatID, v) {
		return nil, roomErr("not_group_member", "Telegram group membership is required", 403)
	}
	admitted := memberOf(rec, ownerID) != nil
	if !admitted {
		if len(rec.Data.Members) >= rec.Data.Settings.Capacity {
			return nil, roomErr("room_full", "The room is at capacity", 409)
		}
		rec.Data.Members = append(rec.Data.Members, Member{UserID: ownerID, FirstName: "Owner", Role: "participant"})
		rec.Revision++
		if err := s.save(rec); err != nil {
			return nil, err
		}
	}
	out := s.snapshotFor(ctx, rec, ownerID, v)
	if !admitted {
		s.publish(rec.ID, out)
	}
	return out, nil
}

// EndGroup ends the active group room for a chat (Parlay end_group).
func (s *Service) EndGroup(chatID int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.listRecords()
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.Kind == "group" && r.ChatID != nil && *r.ChatID == chatID && r.State != "ended" {
			r.State, r.EndReason = "ended", truncate(reason, 200)
			r.Revision++
			if err := s.save(r); err != nil {
				return err
			}
			s.publish(r.ID, s.snapshot(r, nil, false))
		}
	}
	return nil
}

func (s *Service) groupRecord(chatID int64) (*roomRecord, error) {
	recs, err := s.listRecords()
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.Kind == "group" && r.ChatID != nil && *r.ChatID == chatID && r.State != "ended" {
			return r, nil
		}
	}
	return nil, nil
}

// SetRecovering marks a group room recovering (transient media
// failure); actions then answer 409 room_recovering.
func (s *Service) SetRecovering(ctx context.Context, chatID int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.groupRecord(chatID)
	if err != nil || rec == nil {
		return err
	}
	if err := s.checkActive(rec); err != nil {
		return err
	}
	reason = truncate(reason, 200)
	if rec.State == "recovering" && rec.EndReason == reason {
		return nil
	}
	rec.State, rec.EndReason = "recovering", reason
	rec.Revision++
	if err := s.save(rec); err != nil {
		return err
	}
	s.publish(rec.ID, s.snapshotFor(ctx, rec, rec.OwnerID, nil))
	return nil
}

// PublishPlayback publishes an actual VC playback snapshot into the
// group room and marks it active again (Parlay publish_playback).
func (s *Service) PublishPlayback(ctx context.Context, chatID int64, pb Playback) error {
	actual := groupPlaybackSnapshot(pb, s.nowF())
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.groupRecord(chatID)
	if err != nil || rec == nil {
		return err
	}
	if err := s.checkActive(rec); err != nil {
		return err
	}
	if playbackAnchor(rec.Data.Playback) == playbackAnchor(actual) && rec.State == "active" {
		return nil
	}
	rec.Data.Playback = actual
	rec.State, rec.EndReason = "active", ""
	rec.Revision++
	if err := s.save(rec); err != nil {
		return err
	}
	s.publish(rec.ID, s.snapshotFor(ctx, rec, rec.OwnerID, nil))
	return nil
}

// ExpireDue ends personal rooms past expiry (Parlay _expire_due).
func (s *Service) ExpireDue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.listRecords()
	if err != nil {
		log.Printf("listenroom: expiry sweep: %v", err)
		return
	}
	now := s.nowF()
	for _, r := range recs {
		if r.Kind != "personal" || r.State == "ended" {
			continue
		}
		if exp := expiresOf(r); exp != nil && *exp <= now {
			r.State, r.EndReason = "ended", "expired"
			r.Revision++
			if err := s.save(r); err != nil {
				log.Printf("listenroom: expire %s: %v", r.ID, err)
				continue
			}
			s.publish(r.ID, s.snapshot(r, nil, false))
		}
	}
}

// --- join / snapshot / list -------------------------------------------

func memberOf(rec *roomRecord, userID int64) *Member {
	for i := range rec.Data.Members {
		if rec.Data.Members[i].UserID == userID {
			return &rec.Data.Members[i]
		}
	}
	return nil
}

func contains(xs []int64, x int64) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func removeID(xs []int64, x int64) []int64 {
	out := xs[:0]
	for _, v := range xs {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

func (s *Service) checkActive(rec *roomRecord) error {
	if rec.State == "ended" {
		return roomErr("room_ended", "The room has ended", 410)
	}
	if exp := expiresOf(rec); exp != nil && *exp <= s.nowF() {
		rec.State, rec.EndReason = "ended", "expired"
		rec.Revision++
		_ = s.save(rec)
		return roomErr("room_expired", "The room has expired", 410)
	}
	return nil
}

func expiresOf(rec *roomRecord) *float64 {
	if rec.Data.ExpiresOverride != nil {
		return rec.Data.ExpiresOverride
	}
	return rec.ExpiresAt
}

// Join admits a user (password/invite/capacity/kicked/group checks,
// Parlay join). Re-join refreshes profile fields in the returned
// snapshot without a revision bump.
func (s *Service) Join(ctx context.Context, roomID string, user User, password string, v *Verified) (*Snapshot, error) {
	if user.ID == 0 {
		return nil, roomErr("invalid_user", "Telegram user id is required", 400)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.load(roomID)
	if err != nil {
		return nil, err
	}
	if err := s.checkActive(rec); err != nil {
		return nil, err
	}
	if rec.Kind == "group" && !s.checkMember(ctx, user.ID, *rec.ChatID, v) {
		return nil, roomErr("not_group_member", "Telegram group membership is required", 403)
	}
	existing := memberOf(rec, user.ID)
	if contains(rec.Data.Kicked, user.ID) {
		return nil, roomErr("reentry_required", "The owner must approve re-entry", 403)
	}
	if existing == nil {
		if rec.Kind == "personal" && len(rec.Data.Invited) > 0 && !contains(rec.Data.Invited, user.ID) {
			return nil, roomErr("not_invited", "This personal room is invite-only", 403)
		}
		if len(rec.Data.Members) >= rec.Data.Settings.Capacity {
			return nil, roomErr("room_full", "The room is at capacity", 409)
		}
		if rec.Data.PasswordHash != "" && !verifyPassword(password, rec.Data.PasswordHash) {
			return nil, roomErr("wrong_password", "The room password is incorrect", 403)
		}
		rec.Data.Members = append(rec.Data.Members, memberFrom(user, "participant"))
		rec.Revision++
		if err := s.save(rec); err != nil {
			return nil, err
		}
	} else {
		fresh := memberFrom(user, existing.Role)
		existing.FirstName = fresh.FirstName
		if fresh.PhotoURL != "" {
			existing.PhotoURL = fresh.PhotoURL
		}
	}
	out := s.snapshot(rec, &user.ID, s.checkAuthority(ctx, user.ID, rec, v))
	if existing == nil {
		s.publish(rec.ID, out)
	}
	return out, nil
}

func memberFrom(user User, role string) Member {
	first := user.FirstName
	if first == "" {
		first = strconv.FormatInt(user.ID, 10)
	}
	return Member{UserID: user.ID, FirstName: truncate(first, 128), PhotoURL: truncate(user.PhotoURL, 2000), Role: role}
}

// Snapshot returns the member-only room snapshot.
func (s *Service) Snapshot(ctx context.Context, roomID string, userID int64, v *Verified) (*Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.load(roomID)
	if err != nil {
		return nil, err
	}
	if err := s.checkActive(rec); err != nil {
		return nil, err
	}
	if memberOf(rec, userID) == nil {
		return nil, roomErr("not_admitted", "Join the room before accessing it", 403)
	}
	if contains(rec.Data.Kicked, userID) {
		return nil, roomErr("access_revoked", "Room access was revoked", 403)
	}
	if rec.Kind == "group" && !s.checkMember(ctx, userID, *rec.ChatID, v) {
		return nil, roomErr("not_group_member", "Telegram group membership is required", 403)
	}
	return s.snapshotFor(ctx, rec, userID, v), nil
}

// ListForUser returns snapshots of active rooms the user is a
// member of (Mini App rooms list; extension over Parlay, which
// only ever handed out one room link at a time).
func (s *Service) ListForUser(ctx context.Context, userID int64) ([]*Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.listRecords()
	if err != nil {
		return nil, err
	}
	out := []*Snapshot{}
	for _, r := range recs {
		if r.State == "ended" || memberOf(r, userID) == nil || contains(r.Data.Kicked, userID) {
			continue
		}
		if exp := expiresOf(r); exp != nil && *exp <= s.nowF() {
			continue
		}
		out = append(out, s.snapshotFor(ctx, r, userID, nil))
	}
	return out, nil
}

// --- membership / authority checks -------------------------------------

type membershipRecord struct {
	Member    bool    `json:"member"`
	Authority bool    `json:"authority"`
	ExpiresAt float64 `json:"expires_at"`
}

// RecordMembership stores a core-verified membership fact (the core
// checked TDLib live) for gateway checks. TTL bounds staleness.
func (s *Service) RecordMembership(userID, chatID int64, member, authority bool, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	raw, _ := json.Marshal(membershipRecord{Member: member, Authority: authority, ExpiresAt: s.nowF() + ttl.Seconds()})
	return s.st.KVPut(store.BucketMembershipCache, fmt.Sprintf("%d:%d", chatID, userID), raw)
}

func (s *Service) cachedMembership(userID, chatID int64) (membershipRecord, bool) {
	raw, found, err := s.st.KVGet(store.BucketMembershipCache, fmt.Sprintf("%d:%d", chatID, userID))
	if err != nil || !found {
		return membershipRecord{}, false
	}
	var m membershipRecord
	if json.Unmarshal(raw, &m) != nil || m.ExpiresAt <= s.nowF() {
		return membershipRecord{}, false
	}
	return m, true
}

func (s *Service) checkMember(ctx context.Context, userID, chatID int64, v *Verified) bool {
	if v != nil && v.Member != nil {
		return *v.Member
	}
	if s.hooks.Member != nil {
		return s.hooks.Member(ctx, userID, chatID)
	}
	m, ok := s.cachedMembership(userID, chatID)
	return ok && m.Member
}

func (s *Service) checkAuthority(ctx context.Context, userID int64, rec *roomRecord, v *Verified) bool {
	if rec.Kind != "group" {
		return userID == rec.OwnerID
	}
	if v != nil && v.Authority != nil {
		return *v.Authority
	}
	if s.hooks.Authority != nil {
		return s.hooks.Authority(ctx, userID, *rec.ChatID)
	}
	m, ok := s.cachedMembership(userID, *rec.ChatID)
	return ok && m.Authority
}

// --- snapshot rendering -------------------------------------------------

func (s *Service) snapshotFor(ctx context.Context, rec *roomRecord, userID int64, v *Verified) *Snapshot {
	return s.snapshot(rec, &userID, s.checkAuthority(ctx, userID, rec, v))
}

func (s *Service) snapshot(rec *roomRecord, userID *int64, groupAuthority bool) *Snapshot {
	data := rec.Data
	var role string
	personalOwner := false
	if userID != nil {
		if m := memberOf(rec, *userID); m != nil {
			role = m.Role
		}
		personalOwner = rec.Kind == "personal" && *userID == rec.OwnerID
	}
	authority := personalOwner
	if rec.Kind == "group" {
		authority = groupAuthority
	}
	delegated := role == "moderator" && rec.Kind == "personal"
	canShared := authority || delegated
	if rec.Kind == "personal" && data.Settings.OwnerLock && !personalOwner {
		canShared = false
	}
	pending := []int64{}
	if authority {
		pending = append(pending, data.PendingReentry...)
	}
	members := append([]Member(nil), data.Members...)
	for i := range members {
		if _, err := strconv.ParseInt(members[i].FirstName, 10, 64); err == nil {
			// Legacy rooms stored the UID as the name; never show it.
			if members[i].Role == "owner" {
				members[i].FirstName = "Owner"
			} else {
				members[i].FirstName = "Member"
			}
		}
	}
	if members == nil {
		members = []Member{}
	}
	now := s.nowF()
	playback := data.Playback
	if rec.Kind == "group" {
		// Remove transport details from records written by older versions
		// before serving a snapshot or reflecting it into a live session.
		playback = groupPlaybackSnapshot(playback, playback.ServerTime)
		if playback.Status == "playing" && playback.Track != nil && playback.ServerTime > 0 {
			playback.PositionSeconds += math.Max(0, now-playback.ServerTime)
			if playback.Track.Duration != nil {
				playback.PositionSeconds = math.Min(playback.PositionSeconds, *playback.Track.Duration)
			}
		}
		playback.ServerTime = now
	} else {
		playback = Timeline(playback, now)
	}
	return &Snapshot{
		ID: rec.ID, Kind: rec.Kind, OwnerID: rec.OwnerID, ChatID: rec.ChatID,
		Revision: rec.Revision, State: rec.State, ExpiresAt: expiresOf(rec),
		Settings:       SnapshotSettings{Settings: data.Settings, PasswordRequired: data.PasswordHash != ""},
		Members:        members,
		PendingReentry: pending,
		Playback:       playback,
		Permissions: Permissions{
			ManageSettings: authority,
			Queue:          rec.Kind == "personal" && (canShared || data.Settings.QueueAll),
			Control:        canShared || (rec.Kind == "personal" && data.Settings.QueueAll && !data.Settings.OwnerLock),
			Moderate:       canShared,
			Close:          authority,
		},
	}
}

// Timeline extrapolates the authoritative position and rolls over
// finished tracks (Parlay _timeline; personal-room sync anchor).
func Timeline(pb Playback, now float64) Playback {
	out := pb
	out.Queue = append([]Track(nil), pb.Queue...)
	if out.Queue == nil {
		out.Queue = []Track{}
	}
	if out.Status == "playing" && out.Track != nil {
		out.PositionSeconds += math.Max(0, now-out.ServerTime)
		for out.Track != nil && out.Track.Duration != nil && out.PositionSeconds >= *out.Track.Duration {
			out.PositionSeconds -= *out.Track.Duration
			if len(out.Queue) > 0 {
				next := out.Queue[0]
				out.Queue = out.Queue[1:]
				out.Track = &next
			} else {
				out.Track = nil
				out.Status, out.PositionSeconds = "idle", 0
			}
		}
	}
	out.ServerTime = now
	return out
}

// --- subscribe / publish -------------------------------------------------

// Subscribe registers a snapshot listener (buffer 32, Parlay queue
// size). A slow listener gets a disconnect event.
func (s *Service) Subscribe(roomID string) chan Event {
	ch := make(chan Event, 32)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listeners[roomID] == nil {
		s.listeners[roomID] = map[chan Event]struct{}{}
	}
	s.listeners[roomID][ch] = struct{}{}
	return ch
}

// Unsubscribe removes a listener.
func (s *Service) Unsubscribe(roomID string, ch chan Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.listeners[roomID], ch)
}

// publish must be called with s.mu held (all mutation paths hold it).
func (s *Service) publish(roomID string, snap *Snapshot) {
	for ch := range s.listeners[roomID] {
		select {
		case ch <- Event{Type: "snapshot", Snapshot: snap}:
		default:
			// Slow client: drop oldest, deliver disconnect (1013).
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- Event{Type: "disconnect"}:
			default:
			}
		}
	}
}

// --- tracks / passwords ---------------------------------------------------

// CleanTrack validates a search result track (Parlay _clean_track):
// HTTPS YouTube page URLs only.
func CleanTrack(t Track) (Track, error) {
	if t.ID == "" || t.Title == "" {
		return Track{}, roomErr("invalid_track", "Search returned an invalid track", 400)
	}
	if !strings.HasPrefix(t.SourceURL, "https://www.youtube.com/") && !strings.HasPrefix(t.SourceURL, "https://youtu.be/") {
		return Track{}, roomErr("unsupported_source", "Only HTTPS YouTube page URLs are supported", 400)
	}
	out := Track{
		ID: truncate(t.ID, 200), Title: truncate(t.Title, 500),
		SourceURL: truncate(t.SourceURL, 2000), Artist: truncate(t.Artist, 200),
		Thumbnail: truncate(t.Thumbnail, 2000),
	}
	if t.YouTubeID != "" {
		out.YouTubeID = truncate(t.YouTubeID, 32)
	} else if id := YouTubeIDFromURL(t.SourceURL); id != "" {
		out.YouTubeID = id
	}
	if t.Duration != nil && !math.IsNaN(*t.Duration) && !math.IsInf(*t.Duration, 0) {
		d := math.Max(0, *t.Duration)
		out.Duration = &d
	}
	return out, nil
}

// YouTubeIDFromURL extracts an 11-char video id from a YouTube URL.
func YouTubeIDFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	candidate := ""
	switch strings.ToLower(u.Host) {
	case "youtu.be", "www.youtu.be":
		candidate = strings.Split(strings.Trim(u.Path, "/"), "/")[0]
	default:
		candidate = u.Query().Get("v")
		if candidate == "" && strings.HasPrefix(u.Path, "/shorts/") {
			candidate = strings.Split(strings.TrimPrefix(u.Path, "/shorts/"), "/")[0]
		}
	}
	if len(candidate) != 11 {
		return ""
	}
	for _, c := range candidate {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return candidate
}

// groupPlaybackSnapshot accepts metadata about authorized Telegram audio.
// It is not a playback instruction: omit URLs, provider credentials, signed
// artwork, local paths and any value that would start a browser YouTube player.
func groupPlaybackSnapshot(pb Playback, now float64) Playback {
	position := pb.PositionSeconds
	if math.IsNaN(position) || math.IsInf(position, 0) || position < 0 {
		position = 0
	}
	out := Playback{Status: "idle", PositionSeconds: position, ServerTime: now, Queue: []Track{}}
	if pb.Track != nil {
		t := groupTrackMetadata(*pb.Track)
		out.Track = &t
		if pb.Status == "playing" || pb.Status == "paused" {
			out.Status = pb.Status
		}
	}
	for _, q := range pb.Queue[:min(100, len(pb.Queue))] {
		out.Queue = append(out.Queue, groupTrackMetadata(q))
	}
	return out
}

func groupTrackMetadata(t Track) Track {
	label := func(s string, limit int) string {
		if strings.Contains(s, "://") || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
			return ""
		}
		return truncate(s, limit)
	}
	id := t.ID
	if strings.ContainsAny(id, "/\\?#@") {
		id = ""
	}
	title := label(t.Title, 500)
	if title == "" {
		title = "Telegram audio"
	}
	out := Track{ID: truncate(id, 200), Title: title, Artist: label(t.Artist, 200)}
	if t.Duration != nil && !math.IsInf(*t.Duration, 0) && !math.IsNaN(*t.Duration) && *t.Duration > 0 {
		out.Duration = t.Duration
	}
	return out
}

func playbackAnchor(pb Playback) string {
	raw, _ := json.Marshal([]any{pb.Track, pb.Status, pb.PositionSeconds, pb.Queue})
	return string(raw)
}

func hashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	digest, _ := scrypt.Key([]byte(password), salt, 16384, 8, 1, 32)
	return fmt.Sprintf("scrypt$16384$8$1$%x$%x", salt, digest)
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, err1 := strconv.Atoi(parts[1])
	r, err2 := strconv.Atoi(parts[2])
	p, err3 := strconv.Atoi(parts[3])
	salt, err4 := hex.DecodeString(parts[4])
	expected, err5 := hex.DecodeString(parts[5])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return false
	}
	actual, err := scrypt.Key([]byte(password), salt, n, r, p, len(expected))
	if err != nil {
		return false
	}
	return hmac.Equal(actual, expected)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

package listenroom

// The 12 room actions (Parlay rooms/service.py _apply, inv-parlay
// §4): settings, queue_add, force_play, pause, resume, skip, kick,
// moderator, request_reentry, approve_reentry, leave, close,
// appearance. All member-gated, action_id-idempotent (replay
// returns the stored snapshot; reuse with a different payload is
// 409), expected_revision optimistic concurrency (stale is 409 +
// fresh snapshot; request_reentry is exempt, as in Parlay).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"parlay/backend-go/internal/store"
)

// ActionResult is either a snapshot or {status:"pending"}
// (request_reentry).
type ActionResult struct {
	Snapshot *Snapshot `json:"-"`
	Pending  bool      `json:"-"`
}

// MarshalJSON renders pending as {"status":"pending"} and a
// snapshot as itself (Parlay action return shapes).
func (r *ActionResult) MarshalJSON() ([]byte, error) {
	if r.Pending {
		return []byte(`{"status":"pending"}`), nil
	}
	return json.Marshal(r.Snapshot)
}

type payload map[string]json.RawMessage

func (p payload) has(key string) bool { _, ok := p[key]; return ok }

func (p payload) str(key string) (string, bool) {
	raw, ok := p[key]
	if !ok {
		return "", false
	}
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return "", false
	}
	return v, true
}

func (p payload) boolean(key string) (bool, bool) {
	raw, ok := p[key]
	if !ok {
		return false, false
	}
	var v bool
	if json.Unmarshal(raw, &v) != nil {
		return false, false
	}
	return v, true
}

// integer accepts only integral JSON numbers (Python isinstance
// int, bool excluded).
func (p payload) integer(key string) (int64, bool) {
	raw, ok := p[key]
	if !ok {
		return 0, false
	}
	var v json.Number
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return 0, false
	}
	n, err := v.Int64()
	return n, err == nil
}

// Action applies one revisioned idempotent room action.
func (s *Service) Action(ctx context.Context, roomID string, userID int64, actionID string, expectedRevision int64, action string, rawPayload json.RawMessage, v *Verified) (*ActionResult, error) {
	if len(actionID) < 1 || len(actionID) > 128 {
		return nil, roomErr("invalid_action_id", "action_id is required", 400)
	}
	if len(rawPayload) == 0 {
		rawPayload = json.RawMessage(`{}`)
	}
	var pl payload
	if json.Unmarshal(rawPayload, &pl) != nil || pl == nil {
		return nil, roomErr("invalid_payload", "payload must be an object", 400)
	}
	// Digest over the canonical form, like Parlay's sort_keys dump.
	var canonical any
	_ = json.Unmarshal(rawPayload, &canonical)
	digestRaw, _ := json.Marshal([]any{expectedRevision, action, canonical})
	digestSum := sha256.Sum256(digestRaw)
	digest := hex.EncodeToString(digestSum[:])

	s.mu.Lock()
	rec, err := s.load(roomID)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.checkActive(rec); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if rec.State == "recovering" {
		s.mu.Unlock()
		return nil, roomErr("room_recovering", "Room playback is recovering. Refresh and retry.", 409)
	}
	member := memberOf(rec, userID)
	reentryRequest := action == "request_reentry" && contains(rec.Data.Kicked, userID) && member == nil
	if rec.Kind == "group" && !s.checkMember(ctx, userID, *rec.ChatID, v) {
		s.mu.Unlock()
		return nil, roomErr("not_group_member", "Telegram group membership is required", 403)
	}
	actor := member
	if actor == nil && reentryRequest {
		actor = &Member{UserID: userID, Role: "participant"}
	}
	if actor == nil || (contains(rec.Data.Kicked, userID) && !reentryRequest) {
		s.mu.Unlock()
		return nil, roomErr("access_revoked", "Room access is not active", 403)
	}

	// The Mini App's search resolves official browser-player links, not
	// sources authorized for redistribution into Telegram voice. No
	// group upload/library selector has been verified for this surface.
	if rec.Kind == "group" && (action == "queue_add" || action == "force_play") {
		s.mu.Unlock()
		return nil, roomErr("unsupported_source", "Add audio you have permission to play directly in the Telegram group. YouTube plays only in the browser player.", 422)
	}

	// Idempotent replay.
	actionKey := fmt.Sprintf("%s:%d:%s", roomID, userID, actionID)
	if raw, found, err := s.st.KVGet(store.BucketListenRoomActions, actionKey); err == nil && found {
		var prev actionRecord
		if json.Unmarshal(raw, &prev) == nil {
			s.mu.Unlock()
			if !hmac.Equal([]byte(prev.Digest), []byte(digest)) {
				return nil, roomErr("action_id_reused", "action_id was already used for another request", 409)
			}
			var snap Snapshot
			if json.Unmarshal(prev.Snapshot, &snap) == nil && snap.ID != "" {
				if snap.Kind == "group" {
					snap.Playback = groupPlaybackSnapshot(snap.Playback, snap.Playback.ServerTime)
					snap.Permissions.Queue = false
				}
				return &ActionResult{Snapshot: &snap}, nil
			}
			return &ActionResult{Pending: true}, nil
		}
	}
	if rec.Revision != expectedRevision && !reentryRequest {
		snap := s.snapshotFor(ctx, rec, userID, v)
		s.mu.Unlock()
		return nil, &Error{Code: "stale_revision", Message: "Room state changed. Refresh and retry.", Status: 409, Snapshot: snap}
	}

	var resolved *Track
	if action == "queue_add" || action == "force_play" {
		query, ok := pl.str("query")
		if !ok || strings.TrimSpace(query) == "" || len(query) > 500 {
			s.mu.Unlock()
			return nil, roomErr("invalid_query", "query must be a non-empty string", 400)
		}
		if s.hooks.Search == nil {
			s.mu.Unlock()
			return nil, roomErr("search_unsupported", "Media search is not configured", 501)
		}
		tracks, serr := s.hooks.Search(ctx, strings.TrimSpace(query))
		if serr != nil {
			s.mu.Unlock()
			return nil, roomErr("search_failed", "Media search failed: "+serr.Error(), 502)
		}
		if len(tracks) == 0 {
			s.mu.Unlock()
			return nil, roomErr("track_not_found", "No playable track was found", 404)
		}
		clean, cerr := CleanTrack(tracks[0])
		if cerr != nil {
			s.mu.Unlock()
			return nil, cerr
		}
		resolved = &clean
	}

	notify, playbackCall, forceState, aerr := s.apply(ctx, rec, actor, action, pl, resolved, v)
	if aerr != nil {
		s.mu.Unlock()
		return nil, aerr
	}
	if playbackCall != nil {
		if s.hooks.Playback == nil {
			s.mu.Unlock()
			return nil, roomErr("playback_unavailable", "Group playback is not configured", 503)
		}
		pctx, cancel := context.WithTimeout(ctx, s.PlaybackTimeout)
		actual, perr := s.hooks.Playback(pctx, *rec.ChatID, playbackCall.action, playbackCall.track, userID)
		cancel()
		if perr != nil {
			s.mu.Unlock()
			if pctx.Err() == context.DeadlineExceeded {
				return nil, roomErr("playback_timeout", "Group playback timed out. Retry the action.", 504)
			}
			log.Printf("listenroom: playback action failed: %v", perr)
			return nil, roomErr("playback_unavailable", "That song could not start. Try again, or pick another song.", 503)
		}
		if actual == nil {
			s.mu.Unlock()
			return nil, roomErr("playback_unavailable", "Group playback did not confirm the action", 503)
		}
		clean := groupPlaybackSnapshot(*actual, s.nowF())
		// Reload: the VC bridge may have published playback meanwhile.
		fresh, lerr := s.load(roomID)
		if lerr != nil {
			s.mu.Unlock()
			return nil, lerr
		}
		rec = fresh
		if err := s.checkActive(rec); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if rec.State == "recovering" {
			s.mu.Unlock()
			return nil, roomErr("room_recovering", "Room playback is recovering. Refresh and retry.", 409)
		}
		rec.Data.Playback = clean
	}

	rec.Revision++
	if forceState != "" {
		rec.State = forceState
	} else if playbackCall != nil {
		rec.State = "active"
	}
	var result *ActionResult
	var publication *Snapshot
	if reentryRequest {
		result = &ActionResult{Pending: true}
		publication = s.snapshotFor(ctx, rec, rec.OwnerID, v)
	} else {
		snap := s.snapshotFor(ctx, rec, userID, v)
		result = &ActionResult{Snapshot: snap}
		publication = snap
	}
	if err := s.save(rec); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	outRaw, _ := json.Marshal(result)
	recRaw, _ := json.Marshal(actionRecord{Digest: digest, Snapshot: outRaw, At: s.nowF()})
	if err := s.st.KVPut(store.BucketListenRoomActions, actionKey, recRaw); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.publish(roomID, publication)
	s.mu.Unlock()

	if notify && s.hooks.OnReentry != nil {
		s.hooks.OnReentry(rec.OwnerID, roomID, userID)
	}
	if resolved != nil && (action == "queue_add" || action == "force_play") && s.hooks.OnAction != nil {
		eventID := fmt.Sprintf("%s:%d:%s", roomID, userID, actionID)
		track := *resolved
		if track.YouTubeID == "" {
			track.YouTubeID = YouTubeIDFromURL(track.SourceURL)
		}
		s.hooks.OnAction(roomID, userID, action, track, eventID)
	}
	return result, nil
}

type playbackCall struct {
	action string
	track  *Track
}

// apply mutates rec.Data for one action. Returns notify (re-entry
// DM), a group playback call to confirm, and a forced end state.
func (s *Service) apply(ctx context.Context, rec *roomRecord, actor *Member, action string, pl payload, resolved *Track, v *Verified) (bool, *playbackCall, string, error) {
	uid, role := actor.UserID, actor.Role
	personalOwner := rec.Kind == "personal" && uid == rec.OwnerID
	moderator := role == "moderator"
	settings := &rec.Data.Settings
	authority := personalOwner
	if rec.Kind == "group" {
		authority = s.checkAuthority(ctx, uid, rec, v)
	}
	privileged := authority
	delegated := moderator && rec.Kind == "personal"
	canShared := privileged || delegated

	switch action {
	case "settings":
		if !privileged {
			return false, nil, "", roomErr("owner_lock", "Only the room authority can change settings", 403)
		}
		allowed := map[string]bool{"capacity": true, "password": true, "owner_lock": true, "queue_all": true, "theme": true, "tv_size": true, "duration": true}
		for key := range pl {
			if !allowed[key] {
				return false, nil, "", roomErr("invalid_settings", "Unknown setting", 400)
			}
		}
		if pl.has("capacity") {
			capN, ok := pl.integer("capacity")
			if !ok || capN < 2 || capN > 15 {
				return false, nil, "", roomErr("invalid_capacity", "capacity must be from 2 to 15", 400)
			}
			if int(capN) < len(rec.Data.Members) {
				return false, nil, "", roomErr("capacity_below_members", "capacity is below current membership", 400)
			}
			settings.Capacity = int(capN)
		}
		if pl.has("password") {
			if rec.Kind != "personal" {
				return false, nil, "", roomErr("unsupported_setting", "Group rooms do not use room passwords", 400)
			}
			password, ok := pl.str("password")
			if !ok || len(password) > 128 {
				return false, nil, "", roomErr("invalid_password", "password must be at most 128 characters", 400)
			}
			if password == "" {
				rec.Data.PasswordHash = ""
			} else {
				rec.Data.PasswordHash = hashPassword(password)
			}
		}
		for _, key := range []string{"owner_lock", "queue_all"} {
			if pl.has(key) {
				val, ok := pl.boolean(key)
				if !ok {
					return false, nil, "", roomErr("invalid_settings", key+" must be boolean", 400)
				}
				if key == "owner_lock" {
					settings.OwnerLock = val
				} else {
					settings.QueueAll = val
				}
			}
		}
		for _, key := range []string{"theme", "tv_size"} {
			if pl.has(key) {
				val, ok := pl.str(key)
				if !ok || len(val) > 64 {
					return false, nil, "", roomErr("invalid_settings", key+" must be a short string", 400)
				}
				if key == "theme" {
					settings.Theme = val
				} else {
					settings.TVSize = val
				}
			}
		}
		if pl.has("duration") {
			if rec.Kind != "personal" {
				return false, nil, "", roomErr("unsupported_setting", "Group rooms do not expire by duration", 400)
			}
			duration, ok := pl.integer("duration")
			if !ok || duration < 300 || duration > 86400 {
				return false, nil, "", roomErr("invalid_duration", "duration must be from 300 to 86400 seconds", 400)
			}
			exp := rec.CreatedAt + float64(duration)
			rec.Data.ExpiresOverride = &exp
		}
	case "queue_add", "force_play":
		if !(canShared || settings.QueueAll) {
			return false, nil, "", roomErr("queue_forbidden", "Queue changes are restricted", 403)
		}
		if settings.OwnerLock && !personalOwner && rec.Kind == "personal" {
			return false, nil, "", roomErr("owner_lock", "Owner Lock is enabled", 403)
		}
		if action == "queue_add" && rec.Data.Playback.Track != nil {
			rec.Data.Playback.Queue = append(rec.Data.Playback.Queue, *resolved)
		} else {
			rec.Data.Playback.Track = resolved
			rec.Data.Playback.Status = "playing"
			rec.Data.Playback.PositionSeconds = 0
			rec.Data.Playback.ServerTime = s.nowF()
		}
	case "pause", "resume", "skip":
		if !(canShared || (rec.Kind == "personal" && settings.QueueAll && !settings.OwnerLock)) {
			return false, nil, "", roomErr("control_forbidden", "Playback controls are restricted", 403)
		}
		if rec.Kind == "group" {
			return false, &playbackCall{action: action}, "", nil
		}
		pb := Timeline(rec.Data.Playback, s.nowF())
		switch {
		case action == "pause":
			pb.Status = "paused"
		case action == "resume" && pb.Track != nil:
			pb.Status = "playing"
			pb.ServerTime = s.nowF()
		default: // skip, or resume with queue waiting
			if len(pb.Queue) > 0 {
				next := pb.Queue[0]
				pb.Queue = pb.Queue[1:]
				pb.Track = &next
			} else {
				pb.Track = nil
			}
			if pb.Track != nil {
				pb.Status = "playing"
			} else {
				pb.Status = "idle"
			}
			pb.PositionSeconds, pb.ServerTime = 0, s.nowF()
		}
		rec.Data.Playback = pb
	case "kick":
		target, err := targetOf(pl)
		if err != nil {
			return false, nil, "", err
		}
		targetMember := memberOf(rec, target)
		targetAuthority := rec.Kind == "group" && s.checkAuthority(ctx, target, rec, nil)
		protected := moderator && !privileged && targetMember != nil &&
			(targetMember.Role == "owner" || targetMember.Role == "moderator" || targetAuthority)
		if !canShared || (rec.Kind == "personal" && target == rec.OwnerID) || protected {
			return false, nil, "", roomErr("moderation_forbidden", "This member cannot be removed", 403)
		}
		members := rec.Data.Members[:0]
		for _, m := range rec.Data.Members {
			if m.UserID != target {
				members = append(members, m)
			}
		}
		rec.Data.Members = members
		if !contains(rec.Data.Kicked, target) {
			rec.Data.Kicked = append(rec.Data.Kicked, target)
		}
		rec.Data.PendingReentry = removeID(rec.Data.PendingReentry, target)
	case "moderator":
		if !personalOwner {
			return false, nil, "", roomErr("moderation_forbidden", "Only the personal room owner can delegate", 403)
		}
		target, err := targetOf(pl)
		if err != nil {
			return false, nil, "", err
		}
		found := memberOf(rec, target)
		if found == nil || target == rec.OwnerID {
			return false, nil, "", roomErr("member_not_found", "Member was not found", 404)
		}
		if enabled, _ := pl.boolean("enabled"); enabled {
			found.Role = "moderator"
		} else {
			found.Role = "participant"
		}
	case "request_reentry":
		if !contains(rec.Data.Kicked, uid) {
			return false, nil, "", roomErr("reentry_not_required", "Re-entry approval is not required", 400)
		}
		if !contains(rec.Data.PendingReentry, uid) {
			rec.Data.PendingReentry = append(rec.Data.PendingReentry, uid)
			return true, nil, "", nil
		}
	case "approve_reentry":
		if !privileged {
			return false, nil, "", roomErr("owner_required", "Only the room authority can approve re-entry", 403)
		}
		target, err := targetOf(pl)
		if err != nil {
			return false, nil, "", err
		}
		if !contains(rec.Data.PendingReentry, target) {
			return false, nil, "", roomErr("request_not_found", "No pending re-entry request", 404)
		}
		rec.Data.PendingReentry = removeID(rec.Data.PendingReentry, target)
		rec.Data.Kicked = removeID(rec.Data.Kicked, target)
		if !contains(rec.Data.Invited, target) {
			rec.Data.Invited = append(rec.Data.Invited, target)
		}
	case "leave":
		if personalOwner {
			return false, nil, "ended", nil
		}
		members := rec.Data.Members[:0]
		for _, m := range rec.Data.Members {
			if m.UserID != uid {
				members = append(members, m)
			}
		}
		rec.Data.Members = members
	case "close":
		if !privileged {
			code := "owner_required"
			if rec.Kind == "group" {
				code = "group_authority_required"
			}
			return false, nil, "", roomErr(code, "Room authority is required", 403)
		}
		return false, nil, "ended", nil
	case "appearance":
		for _, key := range []string{"avatar", "outfit"} {
			if pl.has(key) {
				val, ok := pl.str(key)
				if !ok || len(val) > 64 {
					return false, nil, "", roomErr("invalid_appearance", key+" must be a short string", 400)
				}
				// actor points into rec.Data.Members for members.
				if m := memberOf(rec, uid); m != nil {
					if key == "avatar" {
						m.Avatar = val
					} else {
						m.Outfit = val
					}
				}
			}
		}
	default:
		return false, nil, "", roomErr("unknown_action", "Unsupported room action", 400)
	}
	return false, nil, "", nil
}

func targetOf(pl payload) (int64, error) {
	target, ok := pl.integer("user_id")
	if !ok {
		return 0, roomErr("invalid_user", "user_id must be an integer", 400)
	}
	return target, nil
}

package store

// Step-5 buckets: Compass consent/callbacks, the shared feedback
// outbox, membership audit, VC activity.
//
// Persistence map (Parlay Python -> unified stack):
//
//	ml/store.py tracks/preferences/events/exposures/jobs (SQLite)
//	  -> stays SQLite inside services/ml-python/compass/ (the ML
//	     service owns its catalog/model state, DESIGN-UNIFY §6);
//	     the broker never reads it directly.
//	bot.py _BotState bot_dm_consent (SQLite) -> compass_consent
//	bot.py _BotState bot_callbacks  (SQLite) -> compass_callbacks
//	membership/store.py AuditLogStore (JSONL, 0600)
//	  -> membership_audit (append-only, sequence-keyed; the bbolt
//	     file itself is 0600 in a 0700 dir, same owner-only rule)
//	activity.py activity table (SQLite)      -> vc_activity
//	(new) shared feedback/play event stream  -> feedback_outbox:
//	     one append-only stream feeding BOTH Compass and
//	     Parlay-ML, so the two rankers never see different
//	     feedback and the user never gets double recommendations
//	     (DESIGN-UNIFY §6.4). Consumers track their own cursor;
//	     rows are never mutated after append.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.etcd.io/bbolt"
)

// --- compass_consent: private-delivery consent per user --------------

// SetCompassConsent records whether userID may receive private
// Compass delivery (Parlay bot_dm_consent; set on /start in DM,
// cleared when a delivery proves the user blocked the bot).
func (s *Store) SetCompassConsent(userID int64, eligible bool) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketCompassConsent).Put(
			userKey(userID), []byte(strconv.FormatBool(eligible)))
	})
}

// CompassConsent reports the stored consent (false when absent).
func (s *Store) CompassConsent(userID int64) (bool, error) {
	eligible := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bucketCompassConsent).Get(userKey(userID))
		eligible = string(raw) == "true"
		return nil
	})
	return eligible, err
}

// RecordLastPlay stores when/where user last played (hourly-picks
// recent-play gate + group fallback target, user order 2026-12-13).
func (s *Store) RecordLastPlay(userID, chatID, unix int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		v := strconv.FormatInt(unix, 10) + ":" + strconv.FormatInt(chatID, 10)
		return tx.Bucket(bucketCompassConsent).Put(
			append(userKey(userID), []byte(":lastplay")...), []byte(v))
	})
}

// LastPlay returns (unix, chatID, found).
func (s *Store) LastPlay(userID int64) (int64, int64, bool, error) {
	var unix, chatID int64
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bucketCompassConsent).Get(
			append(userKey(userID), []byte(":lastplay")...))
		if raw == nil {
			return nil
		}
		parts := strings.SplitN(string(raw), ":", 2)
		if len(parts) != 2 {
			return nil
		}
		unix, _ = strconv.ParseInt(parts[0], 10, 64)
		chatID, _ = strconv.ParseInt(parts[1], 10, 64)
		found = unix > 0
		return nil
	})
	return unix, chatID, found, err
}

// DeleteCompassConsent drops a user's consent row (/compass delete).
func (s *Store) DeleteCompassConsent(userID int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketCompassConsent).Delete(userKey(userID))
	})
}

// --- compass_callbacks: owner-bound opaque callback tokens -----------

// CompassCallback is one owner-bound callback token (Parlay
// bot_callbacks): the button carries only the token; kind/payload
// stay server-side, and Result makes a re-tap idempotent.
type CompassCallback struct {
	Token   string          `json:"token"`
	OwnerID int64           `json:"owner_id"`
	Kind    string          `json:"kind"` // compass_feedback
	Payload json.RawMessage `json:"payload"`
	Result  json.RawMessage `json:"result,omitempty"`
}

// PutCompassCallback stores a freshly minted callback token.
func (s *Store) PutCompassCallback(cb CompassCallback) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketCompassCallbacks), tokenKey(cb.Token), cb)
	})
}

// GetCompassCallback returns the callback for token, if it exists.
func (s *Store) GetCompassCallback(token string) (CompassCallback, bool, error) {
	var cb CompassCallback
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketCompassCallbacks), tokenKey(token), &cb)
		return err
	})
	return cb, found, err
}

// SaveCompassCallbackResult records the outcome of a callback tap
// exactly once (Parlay _BotState.save_result): if a result already
// exists it is returned unchanged and nothing is written.
func (s *Store) SaveCompassCallbackResult(token string, result json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCompassCallbacks)
		var cb CompassCallback
		found, err := getJSON(b, tokenKey(token), &cb)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("store: unknown compass callback %q", token)
		}
		if len(cb.Result) > 0 {
			out = cb.Result
			return nil
		}
		cb.Result = result
		out = result
		return putJSON(b, tokenKey(token), cb)
	})
	return out, err
}

// DeleteCompassCallbacksForUser drops every callback token a user
// owns (/compass delete must not leave live +/- buttons behind).
func (s *Store) DeleteCompassCallbacksForUser(userID int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCompassCallbacks)
		var doomed [][]byte
		err := b.ForEach(func(k, v []byte) error {
			var cb CompassCallback
			if err := json.Unmarshal(v, &cb); err == nil && cb.OwnerID == userID {
				doomed = append(doomed, append([]byte(nil), k...))
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range doomed {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- feedback_outbox: the shared Compass + Parlay-ML event stream ----

// FeedbackEvent is one row of the shared stream. EventType uses the
// Compass vocabulary (play/listen/like/positive/click/dislike/
// negative/skip); TrackID is the canonical "<source>:<id>" when the
// source is known, else the bare id the ranker catalogued.
type FeedbackEvent struct {
	Seq       uint64          `json:"seq"`
	EventID   string          `json:"event_id"`
	UserID    int64           `json:"user_id"`
	TrackID   string          `json:"track_id"`
	EventType string          `json:"event_type"`
	Context   json.RawMessage `json:"context,omitempty"`
	CreatedAt int64           `json:"created_at"` // unix seconds
}

// AppendFeedbackEvent appends one event and returns its sequence.
// Append-only: consumers (Compass now, Parlay-ML in step 6) read
// from their own cursor and never mutate rows.
func (s *Store) AppendFeedbackEvent(ev FeedbackEvent) (uint64, error) {
	var seq uint64
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketFeedbackOutbox)
		next, err := b.NextSequence()
		if err != nil {
			return err
		}
		seq = next
		ev.Seq = seq
		return putJSON(b, posKey(int(seq)), ev)
	})
	return seq, err
}

// FeedbackEventsAfter returns up to limit events with Seq > after,
// in sequence order (the consumer cursor read).
func (s *Store) FeedbackEventsAfter(after uint64, limit int) ([]FeedbackEvent, error) {
	var out []FeedbackEvent
	err := s.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(bucketFeedbackOutbox).Cursor()
		for k, v := c.Seek(posKey(int(after) + 1)); k != nil; k, v = c.Next() {
			if limit > 0 && len(out) >= limit {
				break
			}
			var ev FeedbackEvent
			if err := json.Unmarshal(v, &ev); err != nil {
				return fmt.Errorf("store: corrupt feedback event: %w", err)
			}
			out = append(out, ev)
		}
		return nil
	})
	return out, err
}

// --- membership_audit: append-only join/leave audit ------------------

// MembershipAudit is one add/remove of the assistant account
// (Parlay membership/events.py MembershipEvent.as_record, plus the
// account it concerns — the unified stack watches the assistant
// session, and the bot session's own changes are recorded too when
// core forwards them).
type MembershipAudit struct {
	Seq       uint64 `json:"seq"`
	AccountID int64  `json:"account_id"`
	Action    string `json:"action"` // added | removed
	ChatID    int64  `json:"chat_id"`
	ChatTitle string `json:"chat_title,omitempty"`
	AdderID   int64  `json:"adder_id,omitempty"` // 0 = unknown
	AdderName string `json:"adder_name,omitempty"`
	At        int64  `json:"at"` // unix seconds
}

// AppendMembershipAudit appends one audit row, returning its seq.
func (s *Store) AppendMembershipAudit(row MembershipAudit) (uint64, error) {
	var seq uint64
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketMembershipAudit)
		next, err := b.NextSequence()
		if err != nil {
			return err
		}
		seq = next
		row.Seq = seq
		return putJSON(b, posKey(int(seq)), row)
	})
	return seq, err
}

// ListMembershipAudit returns the newest limit rows, newest first.
func (s *Store) ListMembershipAudit(limit int) ([]MembershipAudit, error) {
	var out []MembershipAudit
	err := s.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(bucketMembershipAudit).Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			if limit > 0 && len(out) >= limit {
				break
			}
			var row MembershipAudit
			if err := json.Unmarshal(v, &row); err != nil {
				return fmt.Errorf("store: corrupt membership audit row: %w", err)
			}
			out = append(out, row)
		}
		return nil
	})
	return out, err
}

// --- vc_activity: per-(account, chat) voice-chat activity ------------

// VCActivity is Parlay activity.py's _Activity row: call identity,
// call/membership state, media transport, participant-list version,
// and the one-shot unavailable reason.
type VCActivity struct {
	AccountID         int64  `json:"account_id"`
	ChatID            int64  `json:"chat_id"`
	CallID            int64  `json:"call_id,omitempty"`
	AccessHash        int64  `json:"access_hash,omitempty"`
	CallState         string `json:"call_state"` // active|inactive|unknown
	Membership        string `json:"membership"` // joined|left|unknown
	Transport         bool   `json:"transport"`
	Version           int64  `json:"version,omitempty"`
	HasVersion        bool   `json:"has_version,omitempty"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	UpdatedAt         int64  `json:"updated_at"` // unix seconds
}

func activityKey(accountID, chatID int64) []byte {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(accountID))
	binary.BigEndian.PutUint64(b[8:], uint64(chatID))
	return b[:]
}

// PutVCActivity stores (replaces) one activity row.
func (s *Store) PutVCActivity(row VCActivity) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketVCActivity),
			activityKey(row.AccountID, row.ChatID), row)
	})
}

// GetVCActivity returns one activity row, if recorded.
func (s *Store) GetVCActivity(accountID, chatID int64) (VCActivity, bool, error) {
	var row VCActivity
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketVCActivity),
			activityKey(accountID, chatID), &row)
		return err
	})
	return row, found, err
}

// FindVCActivityByCall returns the row tracking callID for an
// account (Parlay _find_by_call: participant updates name the call,
// not the chat).
func (s *Store) FindVCActivityByCall(accountID, callID int64) (VCActivity, bool, error) {
	var out VCActivity
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketVCActivity).ForEach(func(_, v []byte) error {
			if found {
				return nil
			}
			var row VCActivity
			if err := json.Unmarshal(v, &row); err != nil {
				return fmt.Errorf("store: corrupt vc activity row: %w", err)
			}
			if row.AccountID == accountID && row.CallID == callID && callID != 0 {
				out, found = row, true
			}
			return nil
		})
	})
	return out, found, err
}

// ListVCActivity returns every row for an account.
func (s *Store) ListVCActivity(accountID int64) ([]VCActivity, error) {
	var out []VCActivity
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketVCActivity).ForEach(func(_, v []byte) error {
			var row VCActivity
			if err := json.Unmarshal(v, &row); err != nil {
				return fmt.Errorf("store: corrupt vc activity row: %w", err)
			}
			if row.AccountID == accountID {
				out = append(out, row)
			}
			return nil
		})
	})
	return out, err
}

// ClearVCActivityTransport clears the transport flag on every row
// for an account (Parlay ActivityTracker.start: connected state
// never survives a restart).
func (s *Store) ClearVCActivityTransport(accountID int64, now int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketVCActivity)
		var rows []VCActivity
		err := b.ForEach(func(_, v []byte) error {
			var row VCActivity
			if err := json.Unmarshal(v, &row); err != nil {
				return fmt.Errorf("store: corrupt vc activity row: %w", err)
			}
			if row.AccountID == accountID && row.Transport {
				row.Transport = false
				row.UpdatedAt = now
				rows = append(rows, row)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := putJSON(b, activityKey(row.AccountID, row.ChatID), row); err != nil {
				return err
			}
		}
		return nil
	})
}

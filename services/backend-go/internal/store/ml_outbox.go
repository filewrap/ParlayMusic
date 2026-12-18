package store

// ML interaction outbox + rec-token store (unification step 6).
// Playback events are enqueued here first (durable, ordered,
// deduped by event_id) and drained by the ml broker to ml-python
// at-least-once; ml-python dedups by event_id, so replay is safe.
// Rec tokens map the short callback-data token core buttons carry
// (64-byte Telegram limit) to the full track/session.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"go.etcd.io/bbolt"
)

// MlOutboxEntry is one queued ML-bound call.
type MlOutboxEntry struct {
	EventID   string          `json:"event_id"`
	Action    string          `json:"action"`
	Payload   json.RawMessage `json:"payload"`
	Seq       uint64          `json:"seq"`
	CreatedAt int64           `json:"created_at"`
}

// MlOutboxCap bounds the outbox; oldest entries drop past it so a
// permanently-down ML cannot grow the DB without bound.
const MlOutboxCap = 100000

// EnqueueMl adds one entry; a duplicate event_id is a no-op.
func (s *Store) EnqueueMl(eventID, action string, payload json.RawMessage) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketMlOutbox)
		if b.Get([]byte(eventID)) != nil {
			return nil
		}
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		entry := MlOutboxEntry{EventID: eventID, Action: action,
			Payload: payload, Seq: seq, CreatedAt: time.Now().Unix()}
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(eventID), raw); err != nil {
			return err
		}
		// Cap: drop oldest by seq.
		if b.Stats().KeyN > MlOutboxCap {
			entries, err := pendingMl(b, 0)
			if err != nil {
				return err
			}
			for _, e := range entries[:len(entries)-MlOutboxCap] {
				_ = b.Delete([]byte(e.EventID))
			}
		}
		return nil
	})
}

func pendingMl(b *bbolt.Bucket, limit int) ([]MlOutboxEntry, error) {
	var out []MlOutboxEntry
	err := b.ForEach(func(_, v []byte) error {
		var e MlOutboxEntry
		if err := json.Unmarshal(v, &e); err == nil {
			out = append(out, e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// PendingMl returns queued entries oldest-first.
func (s *Store) PendingMl(limit int) ([]MlOutboxEntry, error) {
	var out []MlOutboxEntry
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		out, err = pendingMl(tx.Bucket(bucketMlOutbox), limit)
		return err
	})
	return out, err
}

// AckMl deletes delivered entries.
func (s *Store) AckMl(eventIDs []string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketMlOutbox)
		for _, id := range eventIDs {
			if err := b.Delete([]byte(id)); err != nil {
				return fmt.Errorf("store: ack ml %s: %w", id, err)
			}
		}
		return nil
	})
}

// MlOutboxDepth is the queued count.
func (s *Store) MlOutboxDepth() int {
	n := 0
	_ = s.db.View(func(tx *bbolt.Tx) error {
		n = tx.Bucket(bucketMlOutbox).Stats().KeyN
		return nil
	})
	return n
}

var mlRejectedBucket = []byte("ml_outbox_rejected")

// MlRejectedDepth reports records awaiting local inspection without disclosing payloads.
func (s *Store) MlRejectedDepth() int {
	n := 0
	_ = s.db.View(func(tx *bbolt.Tx) error {
		if b := tx.Bucket(mlRejectedBucket); b != nil {
			n = b.Stats().KeyN
		}
		return nil
	})
	return n
}

// QuarantineMl moves a permanently rejected envelope out of the FIFO in the
// same transaction; admins can inspect it without blocking good later events.
func (s *Store) QuarantineMl(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		src := tx.Bucket(bucketMlOutbox)
		v := src.Get([]byte(id))
		if v == nil {
			return nil
		}
		dst, err := tx.CreateBucketIfNotExists(mlRejectedBucket)
		if err != nil {
			return err
		}
		if err = dst.Put([]byte(id), v); err != nil {
			return err
		}
		return src.Delete([]byte(id))
	})
}

// PutMlRec stores a rec-token mapping (JSON value, broker-owned).
func (s *Store) PutMlRec(token string, raw json.RawMessage) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketMlRecs).Put([]byte(token), raw)
	})
}

// GetMlRec reads a rec-token mapping.
func (s *Store) GetMlRec(token string) (json.RawMessage, bool) {
	var out json.RawMessage
	_ = s.db.View(func(tx *bbolt.Tx) error {
		if v := tx.Bucket(bucketMlRecs).Get([]byte(token)); v != nil {
			out = append(json.RawMessage{}, v...)
		}
		return nil
	})
	return out, out != nil
}

// --- shared-feedback cursor (ml_meta) -------------------------------
//
// The Parlay-ML consumer cursor into feedback_outbox (see
// internal/ml FlushSharedFeedback): last Seq forwarded/skipped.
// Persisted so a restart resumes instead of replaying history;
// replay would still be safe (ml-python dedups by event_id).

var mlFeedbackCursorKey = []byte("feedback_cursor")

// MlFeedbackCursor returns the persisted cursor (0 = from start).
func (s *Store) MlFeedbackCursor() uint64 {
	var cursor uint64
	_ = s.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bucketMlMeta).Get(mlFeedbackCursorKey)
		if len(raw) == 8 {
			cursor = binary.BigEndian.Uint64(raw)
		}
		return nil
	})
	return cursor
}

// SetMlFeedbackCursor persists the consumer cursor.
func (s *Store) SetMlFeedbackCursor(seq uint64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], seq)
		return tx.Bucket(bucketMlMeta).Put(mlFeedbackCursorKey, raw[:])
	})
}

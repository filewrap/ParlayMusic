// Package store is the single embedded state store of the unified
// backend (FINAL-ARCHITECTURE.md §1.3 Part 2, OD-5: bbolt). One file,
// <PARLAY_DATA_DIR>/parlay.db (0600 in a 0700 directory), replaces
// Mongo, Redis and the per-service JSON directories. FRESH START
// (OD-2): there is no migration code of any kind — the store starts
// empty and every record in it was written by this backend.
//
// Buckets: rooms, queue (per room), votes, shares, spotify (oauth,
// watch, dislikes, skipcheck), settings, radio, livevoice
// (per-chat persona/transport picks), cache (resolved
// stream URLs + metadata, TTL-aware), downloads (finished download
// runs), dlprefs (per-user download prefs), library (cached-file
// index), plus the step-5 Compass/membership/activity buckets
// (compass_consent, compass_callbacks, feedback_outbox,
// membership_audit, vc_activity — see compass_store.go) and the
// step-4 listen-room buckets (listenrooms, listenroom_actions,
// miniapp_sessions, ws_tickets, listenroom_callbacks,
// bot_dm_consent, listenroom_membership). Values are
// JSON encodings of the model structs, so the
// on-disk form stays readable and the store never needs a schema version.
package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.etcd.io/bbolt"

	"parlay/backend-go/internal/model"
)

var (
	bucketRooms     = []byte("rooms")
	bucketQueue     = []byte("queue")
	bucketVotes     = []byte("votes")
	bucketShares    = []byte("shares")
	bucketSpotify   = []byte("spotify")
	bucketSettings  = []byte("settings")
	bucketRadio     = []byte("radio")
	bucketCache     = []byte("cache")
	bucketDownloads = []byte("downloads")
	bucketDLPrefs   = []byte("dlprefs")
	bucketLibrary   = []byte("library")
	// Step 5 (Compass + membership/activity): Parlay's bot-state
	// SQLite (consent + opaque callbacks), the shared feedback
	// outbox feeding Compass and Parlay-ML, the membership audit
	// log (was a JSONL file), and VC activity state (was SQLite).
	bucketCompassConsent   = []byte("compass_consent")
	bucketCompassCallbacks = []byte("compass_callbacks")
	bucketFeedbackOutbox   = []byte("feedback_outbox")
	bucketMembershipAudit  = []byte("membership_audit")
	bucketVCActivity       = []byte("vc_activity")
	// Step 3 (live voice): per-chat persona/transport picks.
	bucketLiveVoice = []byte("livevoice")
	// Step 4 (listen rooms): authoritative room records, idempotent
	// action log, Mini App sessions, one-time WS tickets, opaque
	// companion-bot callbacks, DM consent, and core-verified group
	// membership cache (Parlay rooms/ + bot.py tables -> bbolt).
	bucketListenRooms       = []byte("listenrooms")
	bucketListenRoomActions = []byte("listenroom_actions")
	bucketMiniAppSessions   = []byte("miniapp_sessions")
	bucketWSTickets         = []byte("ws_tickets")
	bucketListenCallbacks   = []byte("listenroom_callbacks")
	bucketDMConsent         = []byte("bot_dm_consent")
	bucketMembershipCache   = []byte("listenroom_membership")
	// Step 6 (Parlay-ML): interaction outbox, rec-token store,
	// and ml_meta (shared-feedback consumer cursor).
	bucketMlOutbox = []byte("ml_outbox")
	bucketMlRecs   = []byte("ml_rec_items")
	bucketMlMeta   = []byte("ml_meta")
	// Port group B (2026-12-13): file-id song cache (item 12,
	// Music163 store.go song_infos shape), pending upload/import
	// intake records (item 16), and the QR-login MUSIC_U +
	// cache-chat id (items 11/12). The db file is 0600; the
	// MUSIC_U value is never logged or returned over UDS.
	bucketSongCache   = []byte("songcache")
	bucketUploads     = []byte("uploads")
	bucketNetEaseAuth = []byte("netease_auth")
	// Port group C (Mini App favorites/recent/sleep, ParvatiMusic
	// webapp.rs): per-user favorites + recently-played lists and
	// sleep-timer deadlines, keyed fav:<uid> / recent:<uid> /
	// sleep:<uid>:<room>.
	bucketMiniAppLibrary = []byte("miniapp_library")
	// TODO1 group C: crash journal for accepted downloads
	// (music-bot journal.py) and Soulseek PM forwarding state
	// (flows/soulseek_chat.py subscribers/seen/reply_map).
	bucketDownloadJournal = []byte("download_journal")
	bucketSoulseekChat    = []byte("soulseek_chat")
	// TODO1 group D generic KV: chatbot history, rustify companion
	// prefs/history (skippage/magic/profanity whitelist).
	bucketTodo1D = []byte("todo1d")
)

var topBuckets = [][]byte{
	bucketRooms, bucketQueue, bucketVotes, bucketShares,
	bucketSpotify, bucketSettings, bucketRadio,
	bucketCache, bucketDownloads, bucketDLPrefs, bucketLibrary,
	bucketCompassConsent, bucketCompassCallbacks, bucketFeedbackOutbox,
	bucketMembershipAudit, bucketVCActivity, bucketLiveVoice,
	bucketListenRooms, bucketListenRoomActions, bucketMiniAppSessions,
	bucketWSTickets, bucketListenCallbacks, bucketDMConsent,
	bucketMembershipCache, bucketMlOutbox, bucketMlRecs, bucketMlMeta,
	bucketSongCache, bucketUploads, bucketNetEaseAuth,
	bucketMiniAppLibrary, bucketDownloadJournal, bucketSoulseekChat,
	[]byte(BucketReplyMedia), bucketTodo1D,
}

// Listen-room bucket names for the generic KV surface below. The
// listenroom package owns the record shapes; the store owns only
// bucket creation and durability.
const (
	BucketListenRooms       = "listenrooms"
	BucketListenRoomActions = "listenroom_actions"
	BucketMiniAppSessions   = "miniapp_sessions"
	BucketWSTickets         = "ws_tickets"
	BucketListenCallbacks   = "listenroom_callbacks"
	BucketDMConsent         = "bot_dm_consent"
	BucketMembershipCache   = "listenroom_membership"
	// Port group B buckets (see bucketSongCache above).
	BucketSongCache      = "songcache"
	BucketUploads        = "uploads"
	BucketReplyMedia = "reply_media"
	BucketNetEaseAuth    = "netease_auth"
	BucketMiniAppLibrary = "miniapp_library"
	// TODO1 group C buckets.
	BucketDownloadJournal = "download_journal"
	BucketSoulseekChat    = "soulseek_chat"
	BucketTodo1D          = "todo1d"
)

var kvBuckets = map[string][]byte{
	BucketListenRooms:       bucketListenRooms,
	BucketListenRoomActions: bucketListenRoomActions,
	BucketMiniAppSessions:   bucketMiniAppSessions,
	BucketWSTickets:         bucketWSTickets,
	BucketListenCallbacks:   bucketListenCallbacks,
	BucketDMConsent:         bucketDMConsent,
	BucketMembershipCache:   bucketMembershipCache,
	BucketSongCache:         bucketSongCache,
	BucketUploads:           bucketUploads,
	BucketReplyMedia: []byte(BucketReplyMedia),
	BucketNetEaseAuth:       bucketNetEaseAuth,
	BucketMiniAppLibrary:    bucketMiniAppLibrary,
	BucketDownloadJournal:   bucketDownloadJournal,
	BucketSoulseekChat:      bucketSoulseekChat,
	BucketTodo1D:            bucketTodo1D,
}

// Store is a bbolt-backed key-value store for every model struct.
type Store struct {
	db *bbolt.DB
}

// Open creates the data directory (0700) and opens <dir>/parlay.db
// (0600). The file is created with 0600 permissions; an existing
// file keeps its permissions.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create data dir %s: %w", dir, err)
	}
	path := filepath.Join(dir, "parlay.db")
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	err = db.Update(func(tx *bbolt.Tx) error {
		for _, name := range topBuckets {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("store: create bucket %s: %w", name, err)
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database. All writes before Close are durable;
// bbolt is ACID, so a kill -9 between transactions loses nothing
// committed.
func (s *Store) Close() error { return s.db.Close() }

// Path returns the database file path.
func (s *Store) Path() string { return s.db.Path() }

func chatKey(chatID int64) []byte  { return []byte(strconv.FormatInt(chatID, 10)) }
func userKey(userID int64) []byte  { return []byte(strconv.FormatInt(userID, 10)) }
func tokenKey(token string) []byte { return []byte(token) }
func putJSON(b *bbolt.Bucket, key []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put(key, raw)
}
func getJSON(b *bbolt.Bucket, key []byte, dst any) (bool, error) {
	raw := b.Get(key)
	if raw == nil {
		return false, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("store: corrupt record %q: %w", key, err)
	}
	return true, nil
}

// --- rooms: one RoomState per chat -----------------------------------

// PutRoom stores (or replaces) the room state for a chat.
func (s *Store) PutRoom(st model.RoomState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketRooms), chatKey(st.ChatID), st)
	})
}

// GetRoom returns the room state for a chat, or false when the chat
// has no stored room.
func (s *Store) GetRoom(chatID int64) (model.RoomState, bool, error) {
	var st model.RoomState
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketRooms), chatKey(chatID), &st)
		return err
	})
	return st, found, err
}

// DeleteRoom removes the room state and its queue for a chat.
func (s *Store) DeleteRoom(chatID int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.Bucket(bucketRooms).Delete(chatKey(chatID)); err != nil {
			return err
		}
		if err := tx.Bucket(bucketQueue).DeleteBucket(chatKey(chatID)); err != nil && !errors.Is(err, bbolt.ErrBucketNotFound) {
			return err
		}
		return nil
	})
}

// ListRoomIDs returns every chat id with a stored room.
func (s *Store) ListRoomIDs() ([]int64, error) {
	var ids []int64
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketRooms).ForEach(func(k, _ []byte) error {
			id, err := strconv.ParseInt(string(k), 10, 64)
			if err != nil {
				return fmt.Errorf("store: bad room key %q: %w", k, err)
			}
			ids = append(ids, id)
			return nil
		})
	})
	return ids, err
}

// --- queue: per-room ordered queue ------------------------------------
//
// The "queue" bucket holds one sub-bucket per chat, keyed by chat id;
// inside it, each item is keyed by its 0-based position as an 8-byte
// big-endian integer, so cursor order is play order.

func queueBucket(tx *bbolt.Tx, chatID int64) (*bbolt.Bucket, error) {
	return tx.Bucket(bucketQueue).CreateBucketIfNotExists(chatKey(chatID))
}

func posKey(pos int) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(pos))
	return b[:]
}

// PutQueue stores the whole ordered list for a chat (replacing
// whatever was there). Index 0 is the playing track when the room
// is Playing, else the next-up track (queue-port Tier 1, item 10:
// one list, not a waiting-only queue). Positions are renumbered
// 0..n-1 in slice order.
func (s *Store) PutQueue(chatID int64, items []model.QueueItem) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return replaceQueue(tx, chatID, items) })
}

// PutRoomAndQueue commits one recoverable playback state. If either write
// fails, bbolt rolls both back; a restart cannot mix different generations.
func (s *Store) PutRoomAndQueue(st model.RoomState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		if err := putJSON(tx.Bucket(bucketRooms), chatKey(st.ChatID), st); err != nil {
			return err
		}
		return replaceQueue(tx, st.ChatID, st.Queue)
	})
}

func replaceQueue(tx *bbolt.Tx, chatID int64, items []model.QueueItem) error {
	if err := tx.Bucket(bucketQueue).DeleteBucket(chatKey(chatID)); err != nil && !errors.Is(err, bbolt.ErrBucketNotFound) {
		return err
	}
	qb, err := queueBucket(tx, chatID)
	if err != nil {
		return err
	}
	for i, item := range items {
		item.Position = i
		if err := putJSON(qb, posKey(i), item); err != nil {
			return err
		}
	}
	return nil
}

// GetQueue returns the whole ordered list for a chat in play
// order (index 0 is the playing track when the room is Playing).
func (s *Store) GetQueue(chatID int64) ([]model.QueueItem, error) {
	var items []model.QueueItem
	err := s.db.View(func(tx *bbolt.Tx) error {
		qb := tx.Bucket(bucketQueue).Bucket(chatKey(chatID))
		if qb == nil {
			return nil
		}
		return qb.ForEach(func(_, v []byte) error {
			var item model.QueueItem
			if err := json.Unmarshal(v, &item); err != nil {
				return fmt.Errorf("store: corrupt queue item: %w", err)
			}
			items = append(items, item)
			return nil
		})
	})
	return items, err
}

// --- votes: one VoteState per (chat, track) ---------------------------

func voteKey(chatID int64, trackID string) []byte {
	return []byte(strconv.FormatInt(chatID, 10) + ":" + trackID)
}

// PutVote stores a vote round.
func (s *Store) PutVote(v model.VoteState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketVotes), voteKey(v.ChatID, v.Track.ID), v)
	})
}

// GetVote returns the vote round for a track in a chat.
func (s *Store) GetVote(chatID int64, trackID string) (model.VoteState, bool, error) {
	var v model.VoteState
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketVotes), voteKey(chatID, trackID), &v)
		return err
	})
	return v, found, err
}

// DeleteVote removes a vote round.
func (s *Store) DeleteVote(chatID int64, trackID string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketVotes).Delete(voteKey(chatID, trackID))
	})
}

// --- shares: one ShareLink per token ----------------------------------

// PutShare stores a share link by its token.
func (s *Store) PutShare(l model.ShareLink) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketShares), tokenKey(l.Token), l)
	})
}

// GetShare resolves a token to its share link.
func (s *Store) GetShare(token string) (model.ShareLink, bool, error) {
	var l model.ShareLink
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketShares), tokenKey(token), &l)
		return err
	})
	return l, found, err
}

// DeleteShare removes a share link.
func (s *Store) DeleteShare(token string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketShares).Delete(tokenKey(token))
	})
}

// --- spotify: oauth, watches, dislikes, skip-check --------------------
//
// Keys inside the "spotify" bucket:
//   oauth:<userID>      SpotifyState (ciphertext token record)
//   watch:<userID>      "1" while the user is watched
//   dislike:<userID>:<trackID>  "1" while the track is disliked
//   skipcheck:<trackID> SkipCheckRecord

// PutSpotify stores a user's OAuth record. The TokenCiphertext field
// must already hold AES-256-GCM ciphertext; the store never sees a
// plaintext token.
func (s *Store) PutSpotify(st model.SpotifyState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketSpotify), []byte("oauth:"+strconv.FormatInt(st.UserID, 10)), st)
	})
}

// GetSpotify returns a user's OAuth record.
func (s *Store) GetSpotify(userID int64) (model.SpotifyState, bool, error) {
	var st model.SpotifyState
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketSpotify), []byte("oauth:"+strconv.FormatInt(userID, 10)), &st)
		return err
	})
	return st, found, err
}

// DeleteSpotify drops a user's OAuth record (revoke / logout).
func (s *Store) DeleteSpotify(userID int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketSpotify).Delete([]byte("oauth:" + strconv.FormatInt(userID, 10)))
	})
}

// SetWatch starts or stops watching a user.
func (s *Store) SetWatch(userID int64, watched bool) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketSpotify)
		key := []byte("watch:" + strconv.FormatInt(userID, 10))
		if watched {
			return b.Put(key, []byte("1"))
		}
		return b.Delete(key)
	})
}

// IsWatching reports whether a user is watched.
func (s *Store) IsWatching(userID int64) (bool, error) {
	watched := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		watched = tx.Bucket(bucketSpotify).Get([]byte("watch:"+strconv.FormatInt(userID, 10))) != nil
		return nil
	})
	return watched, err
}

// ListWatches returns every watched user id.
func (s *Store) ListWatches() ([]int64, error) {
	var ids []int64
	err := s.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(bucketSpotify).Cursor()
		for k, _ := c.Seek([]byte("watch:")); k != nil && strings.HasPrefix(string(k), "watch:"); k, _ = c.Next() {
			id, err := strconv.ParseInt(strings.TrimPrefix(string(k), "watch:"), 10, 64)
			if err != nil {
				return fmt.Errorf("store: bad watch key %q: %w", k, err)
			}
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// SetDislike adds or removes a user's dislike for a track.
func (s *Store) SetDislike(userID int64, trackID string, disliked bool) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketSpotify)
		key := []byte("dislike:" + strconv.FormatInt(userID, 10) + ":" + trackID)
		if disliked {
			return b.Put(key, []byte("1"))
		}
		return b.Delete(key)
	})
}

// IsDisliked reports whether a user dislikes a track.
func (s *Store) IsDisliked(userID int64, trackID string) (bool, error) {
	disliked := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		disliked = tx.Bucket(bucketSpotify).Get([]byte("dislike:"+strconv.FormatInt(userID, 10)+":"+trackID)) != nil
		return nil
	})
	return disliked, err
}

// PutSkipCheck stores the last skip-check verdict for a track.
func (s *Store) PutSkipCheck(r model.SkipCheckRecord) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketSpotify), []byte("skipcheck:"+r.TrackID), r)
	})
}

// GetSkipCheck returns the last skip-check verdict for a track.
func (s *Store) GetSkipCheck(trackID string) (model.SkipCheckRecord, bool, error) {
	var r model.SkipCheckRecord
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketSpotify), []byte("skipcheck:"+trackID), &r)
		return err
	})
	return r, found, err
}

// --- settings: one ChatSettings per chat ------------------------------

// PutSettings stores the 22-key settings object for a chat.
func (s *Store) PutSettings(chatID int64, st model.ChatSettings) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketSettings), chatKey(chatID), st)
	})
}

// GetSettings returns the stored settings for a chat, or the
// defaults when the chat has none stored yet.
func (s *Store) GetSettings(chatID int64) (model.ChatSettings, bool, error) {
	st := model.DefaultChatSettings()
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketSettings), chatKey(chatID), &st)
		return err
	})
	if !found {
		st = model.DefaultChatSettings()
	}
	return st, found, err
}

// --- radio: one RadioState per chat -----------------------------------

// PutRadio stores the radio state for a chat.
func (s *Store) PutRadio(st model.RadioState) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketRadio), chatKey(st.ChatID), st)
	})
}

// GetRadio returns the radio state for a chat.
func (s *Store) GetRadio(chatID int64) (model.RadioState, bool, error) {
	var st model.RadioState
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketRadio), chatKey(chatID), &st)
		return err
	})
	return st, found, err
}

// DeleteRadio removes the radio state for a chat.
func (s *Store) DeleteRadio(chatID int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketRadio).Delete(chatKey(chatID))
	})
}

// --- cache: TTL-aware resolved tracks -------------------------------
//
// One entry per canonical key "<source>:<track_id>" (see
// resolver.CacheKeyForTrack). The store is dumb storage here: it
// does NOT enforce expiry — the resolver cache layer owns the
// clock and never serves an expired entry (it deletes the entry
// lazily on read). ExpiresAt is unix seconds; 0 means "no expiry
// known" (the cache layer never writes 0 — it always resolves an
// expiry from the CDN signature or the configured fallback TTL).

// CacheEntry is one cached resolved track.
type CacheEntry struct {
	Track     model.Track `json:"track"`
	ExpiresAt int64       `json:"expires_at"` // unix seconds
	CachedAt  int64       `json:"cached_at"`  // unix seconds
	// Negative marks a cached resolve failure (TODO1-B):
	// Track is empty, Error holds the failure text. Served
	// only until ExpiresAt (short TTL), never as a track.
	Negative bool   `json:"negative,omitempty"`
	Error    string `json:"error,omitempty"`
}

// PutCacheEntry stores (or replaces) the cache entry for key.
func (s *Store) PutCacheEntry(key string, e CacheEntry) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketCache), []byte(key), e)
	})
}

// GetCacheEntry returns the cache entry for key, or false when the
// key has no entry.
func (s *Store) GetCacheEntry(key string) (CacheEntry, bool, error) {
	var e CacheEntry
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketCache), []byte(key), &e)
		return err
	})
	return e, found, err
}

// DeleteCacheEntry removes the cache entry for key.
func (s *Store) DeleteCacheEntry(key string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketCache).Delete([]byte(key))
	})
}

// DeleteCacheEntriesForTrack removes EVERY cache entry naming
// this track or carrying this stream URL — the canonical track
// key and every free-text query key that resolved to it.
// Invalidate used to drop only the track key, so the next
// same-query play hit the dead URL again (deep audit B C1).
func (s *Store) DeleteCacheEntriesForTrack(trackID, streamURL string) (int, error) {
	deleted := 0
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCache)
		var keys [][]byte
		_ = b.ForEach(func(k, v []byte) error {
			var e CacheEntry
			if err := json.Unmarshal(v, &e); err != nil {
				return nil
			}
			if (trackID != "" && e.Track.ID == trackID) ||
				(streamURL != "" && e.Track.StreamURL == streamURL) {
				keys = append(keys, append([]byte{}, k...))
			}
			return nil
		})
		for _, k := range keys {
			if err := b.Delete(k); err == nil {
				deleted++
			}
		}
		return nil
	})
	return deleted, err
}

// ListCacheEntries returns every cache entry by key (janitor /
// cap / invalidate-by-track scans; the bucket is cap-bounded).
func (s *Store) ListCacheEntries() (map[string]CacheEntry, error) {
	out := map[string]CacheEntry{}
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketCache).ForEach(func(k, v []byte) error {
			var e CacheEntry
			if err := json.Unmarshal(v, &e); err != nil {
				// Corrupt entry: surface it as expired so the
				// janitor deletes it instead of wedging scans.
				out[string(k)] = CacheEntry{ExpiresAt: 0}
				return nil
			}
			out[string(k)] = e
			return nil
		})
	})
	return out, err
}

// DeleteCacheEntries removes many keys in one transaction.
func (s *Store) DeleteCacheEntries(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucketCache)
		for _, k := range keys {
			if err := b.Delete([]byte(k)); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- downloads: finished download runs ------------------------------
//
// Only finished runs are stored (see model.DownloadRunRecord): a
// live run cannot survive a restart, so the registry persists a
// run when it retires and restores the finished history on boot.

// PutDownloadRun stores (or replaces) a finished run record.
func (s *Store) PutDownloadRun(rec model.DownloadRunRecord) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketDownloads), []byte(rec.ID), rec)
	})
}

// GetDownloadRun returns a finished run record by id.
func (s *Store) GetDownloadRun(id string) (model.DownloadRunRecord, bool, error) {
	var rec model.DownloadRunRecord
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketDownloads), []byte(id), &rec)
		return err
	})
	return rec, found, err
}

// ListDownloadRuns returns every stored finished run record.
func (s *Store) ListDownloadRuns() ([]model.DownloadRunRecord, error) {
	var out []model.DownloadRunRecord
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketDownloads).ForEach(func(_, v []byte) error {
			var rec model.DownloadRunRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("store: corrupt download run: %w", err)
			}
			out = append(out, rec)
			return nil
		})
	})
	return out, err
}

// DeleteDownloadRun removes a finished run record.
func (s *Store) DeleteDownloadRun(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketDownloads).Delete([]byte(id))
	})
}

// --- dlprefs: per-user download prefs --------------------------------

// PutDownloadPrefs stores a user's download prefs (key
// dlpref:<user_id>).
func (s *Store) PutDownloadPrefs(p model.DownloadPrefs) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketDLPrefs), []byte("dlpref:"+strconv.FormatInt(p.UserID, 10)), p)
	})
}

// GetDownloadPrefs returns a user's stored prefs, or false.
func (s *Store) GetDownloadPrefs(userID int64) (model.DownloadPrefs, bool, error) {
	var p model.DownloadPrefs
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketDLPrefs), []byte("dlpref:"+strconv.FormatInt(userID, 10)), &p)
		return err
	})
	return p, found, err
}

// ListDownloadPrefs returns every stored user's prefs.
func (s *Store) ListDownloadPrefs() ([]model.DownloadPrefs, error) {
	var out []model.DownloadPrefs
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketDLPrefs).ForEach(func(_, v []byte) error {
			var p model.DownloadPrefs
			if err := json.Unmarshal(v, &p); err != nil {
				return fmt.Errorf("store: corrupt download prefs: %w", err)
			}
			out = append(out, p)
			return nil
		})
	})
	return out, err
}

// --- library: cached-file index --------------------------------------

// PutLibraryEntry stores (or replaces) one library index entry
// (key = track id).
func (s *Store) PutLibraryEntry(e model.LibraryEntry) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketLibrary), []byte(e.ID), e)
	})
}

// GetLibraryEntry returns the index entry for a track id.
func (s *Store) GetLibraryEntry(id string) (model.LibraryEntry, bool, error) {
	var e model.LibraryEntry
	found := false
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		found, err = getJSON(tx.Bucket(bucketLibrary), []byte(id), &e)
		return err
	})
	return e, found, err
}

// DeleteLibraryEntry removes the index entry for a track id.
func (s *Store) DeleteLibraryEntry(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketLibrary).Delete([]byte(id))
	})
}

// ListLibraryEntries returns every stored index entry.
func (s *Store) ListLibraryEntries() ([]model.LibraryEntry, error) {
	var out []model.LibraryEntry
	err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketLibrary).ForEach(func(_, v []byte) error {
			var e model.LibraryEntry
			if err := json.Unmarshal(v, &e); err != nil {
				return fmt.Errorf("store: corrupt library entry: %w", err)
			}
			out = append(out, e)
			return nil
		})
	})
	return out, err
}

// ClearLibrary drops every stored index entry.
func (s *Store) ClearLibrary() error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.DeleteBucket(bucketLibrary); err != nil {
			return err
		}
		_, err := tx.CreateBucket(bucketLibrary)
		return err
	})
}

// --- livevoice prefs: one record per chat ----------------------------

// PutLiveVoicePrefs stores the chat's live-voice pick.
func (s *Store) PutLiveVoicePrefs(p model.LiveVoicePrefs) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket(bucketLiveVoice), chatKey(p.ChatID), p)
	})
}

// GetLiveVoicePrefs reads the chat's live-voice pick.
func (s *Store) GetLiveVoicePrefs(chatID int64) (model.LiveVoicePrefs, bool, error) {
	var p model.LiveVoicePrefs
	var ok bool
	err := s.db.View(func(tx *bbolt.Tx) error {
		var err error
		ok, err = getJSON(tx.Bucket(bucketLiveVoice), chatKey(chatID), &p)
		return err
	})
	return p, ok, err
}

// --- generic KV (listenroom buckets) ----------------------------------
// Raw JSON values keyed by caller-chosen strings. Only the named
// listen-room buckets are reachable this way; every other bucket
// keeps its typed accessors. Callers serialize compound
// read-modify-write sequences themselves (listenroom.Service holds
// one mutex for all room mutations, stronger than Parlay's
// per-room locks).

func kvBucket(name string) ([]byte, error) {
	b, ok := kvBuckets[name]
	if !ok {
		return nil, fmt.Errorf("store: unknown kv bucket %q", name)
	}
	return b, nil
}

// KVPut stores raw under key in a listen-room bucket.
func (s *Store) KVPut(bucket, key string, raw []byte) error {
	name, err := kvBucket(bucket)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(name).Put([]byte(key), raw)
	})
}

// KVGet returns the raw value for key, or found=false.
func (s *Store) KVGet(bucket, key string) ([]byte, bool, error) {
	name, err := kvBucket(bucket)
	if err != nil {
		return nil, false, err
	}
	var out []byte
	err = s.db.View(func(tx *bbolt.Tx) error {
		if v := tx.Bucket(name).Get([]byte(key)); v != nil {
			out = append([]byte(nil), v...)
		}
		return nil
	})
	return out, out != nil, err
}

// KVDelete removes key (missing key is not an error).
func (s *Store) KVDelete(bucket, key string) error {
	name, err := kvBucket(bucket)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(name).Delete([]byte(key))
	})
}

// KVList returns every key/value in a listen-room bucket.
func (s *Store) KVList(bucket string) (map[string][]byte, error) {
	name, err := kvBucket(bucket)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	err = s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(name).ForEach(func(k, v []byte) error {
			out[string(k)] = append([]byte(nil), v...)
			return nil
		})
	})
	return out, err
}

package library

// File-id song cache + cache chat (port group B item 12; source:
// Music163bot-Go internal/store/store.go SongInfo + /setcachechat
// app.go:192, backing music-bot inline.py _ensure_cached).
//
// The core reports a Telegram file_id here after it sends a
// cached audio file (download delivery, cache-chat pre-upload, or
// an inline cache-on-tap send); inline lib/audio/np then answer
// with real cached audio instead of "Song not cached", and
// /status counts become real (total / by user / by chat —
// Music163 store.Counts).
//
// The cache chat is the chat the core pre-uploads library files
// to when an inline result needs a file_id it does not have yet
// (music-bot uploads to the requester's DM and deletes; a
// dedicated cache chat keeps that out of user DMs — Music163's
// /setcachechat). 0 = unset, fall back to requester DM.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// SongCacheEntry is one cached song's Telegram file_id record
// (Music163 SongInfo field shape).
type SongCacheEntry struct {
	ID          string `json:"id"` // track id (index key)
	FileID      string `json:"file_id"`
	ThumbFileID string `json:"thumb_file_id,omitempty"`
	Title       string `json:"title,omitempty"`
	Artist      string `json:"artist,omitempty"`
	Album       string `json:"album,omitempty"`
	Source      string `json:"source,omitempty"`
	FileExt     string `json:"file_ext,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	DurationSec int64  `json:"duration_sec,omitempty"`
	FromUserID  int64  `json:"from_user_id,omitempty"`
	FromChatID  int64  `json:"from_chat_id,omitempty"`
	UpdatedAt   int64  `json:"updated_at"`
}

const cacheChatKey = "\x00cache_chat_id"

// SongCache is the file-id cache over the store's songcache
// bucket. A nil store = memory-less no-op reads (tests that build
// a Service without deps still answer honestly).
type SongCache struct {
	store *store.Store
}

func NewSongCache(st *store.Store) *SongCache { return &SongCache{store: st} }

// Put records/refreshes one entry (Music163 Save upsert).
func (c *SongCache) Put(e SongCacheEntry) error {
	if c == nil || c.store == nil {
		return fmt.Errorf("song cache store unavailable")
	}
	if e.ID == "" || e.FileID == "" {
		return fmt.Errorf("id and file_id are required")
	}
	e.UpdatedAt = time.Now().Unix()
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return c.store.KVPut(store.BucketSongCache, e.ID, raw)
}

// Get returns the entry for a track id (yt: prefix variants tried,
// same rule as the library index).
func (c *SongCache) Get(id string) (SongCacheEntry, bool) {
	if c == nil || c.store == nil {
		return SongCacheEntry{}, false
	}
	for _, k := range lookupKeys(id) {
		raw, found, err := c.store.KVGet(store.BucketSongCache, k)
		if err != nil || !found {
			continue
		}
		var e SongCacheEntry
		if json.Unmarshal(raw, &e) == nil && e.FileID != "" {
			return e, true
		}
	}
	return SongCacheEntry{}, false
}

// Delete removes one entry, returning its title (Music163
// DeleteByMusicID shape).
func (c *SongCache) Delete(id string) (string, bool, error) {
	e, ok := c.Get(id)
	if !ok {
		return "", false, nil
	}
	if err := c.store.KVDelete(store.BucketSongCache, e.ID); err != nil {
		return "", false, err
	}
	return e.Title, true, nil
}

// List returns every entry (reserved keys excluded).
func (c *SongCache) List() []SongCacheEntry {
	if c == nil || c.store == nil {
		return nil
	}
	all, err := c.store.KVList(store.BucketSongCache)
	if err != nil {
		return nil
	}
	out := make([]SongCacheEntry, 0, len(all))
	for k, raw := range all {
		if strings.HasPrefix(k, "\x00") {
			continue
		}
		var e SongCacheEntry
		if json.Unmarshal(raw, &e) == nil && e.FileID != "" {
			out = append(out, e)
		}
	}
	return out
}

// Counts is Music163 store.Counts: total / by user / by chat.
func (c *SongCache) Counts(userID, chatID int64) (total, byUser, byChat int) {
	for _, e := range c.List() {
		total++
		if userID != 0 && e.FromUserID == userID {
			byUser++
		}
		if chatID != 0 && e.FromChatID == chatID {
			byChat++
		}
	}
	return total, byUser, byChat
}

// CacheChatID returns the configured cache chat (0 = unset).
func (c *SongCache) CacheChatID() int64 {
	if c == nil || c.store == nil {
		return 0
	}
	raw, found, err := c.store.KVGet(store.BucketSongCache, cacheChatKey)
	if err != nil || !found {
		return 0
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return id
}

// SetCacheChatID stores the cache chat (0 clears it).
func (c *SongCache) SetCacheChatID(id int64) error {
	if c == nil || c.store == nil {
		return fmt.Errorf("song cache store unavailable")
	}
	if id == 0 {
		return c.store.KVDelete(store.BucketSongCache, cacheChatKey)
	}
	return c.store.KVPut(store.BucketSongCache, cacheChatKey,
		[]byte(strconv.FormatInt(id, 10)))
}

// --- UDS actions -------------------------------------------------

func (s *Service) songCache() *SongCache {
	if s.deps == nil {
		return NewSongCache(nil)
	}
	return NewSongCache(s.deps.Store)
}

// handleCacheSongPut implements cache.song.put: the core reports
// a file_id it just obtained by sending the audio.
func (s *Service) handleCacheSongPut(_ context.Context, req uds.Request) (any, error) {
	var e SongCacheEntry
	if len(req.Payload) == 0 {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "missing request payload")
	}
	if err := json.Unmarshal(req.Payload, &e); err != nil {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad cache.song.put request: %v", err))
	}
	if err := s.songCache().Put(e); err != nil {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, err.Error())
	}
	return map[string]any{"stored": true, "id": e.ID}, nil
}

func (s *Service) handleCacheSongGet(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		ID string `json:"id"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	if strings.TrimSpace(body.ID) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "id is required")
	}
	e, ok := s.songCache().Get(strings.TrimSpace(body.ID))
	if !ok {
		return map[string]any{"found": false}, nil
	}
	return map[string]any{"found": true, "entry": e}, nil
}

func (s *Service) handleCacheSongDelete(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		ID string `json:"id"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	if strings.TrimSpace(body.ID) == "" {
		return nil, uds.NewHandlerError(uds.ErrBadRequest, "id is required")
	}
	title, ok, err := s.songCache().Delete(strings.TrimSpace(body.ID))
	if err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	return map[string]any{"deleted": ok, "title": title}, nil
}

// handleCacheSongCounts implements cache.song.counts — the real
// /status numbers (Music163 /status).
func (s *Service) handleCacheSongCounts(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		UserID int64 `json:"user_id"`
		ChatID int64 `json:"chat_id"`
	}
	if len(req.Payload) > 0 {
		_ = json.Unmarshal(req.Payload, &body)
	}
	total, byUser, byChat := s.songCache().Counts(body.UserID, body.ChatID)
	return map[string]any{
		"total": total, "by_user": byUser, "by_chat": byChat,
		"cache_chat_id": s.songCache().CacheChatID(),
	}, nil
}

// handleCacheChat implements cache.chat.set / cache.chat.get
// (Music163 /setcachechat; sudo enforced core-side).
func (s *Service) handleCacheChatSet(_ context.Context, req uds.Request) (any, error) {
	var body struct {
		ChatID int64 `json:"chat_id"`
	}
	if len(req.Payload) > 0 {
		if err := json.Unmarshal(req.Payload, &body); err != nil {
			return nil, uds.NewHandlerError(uds.ErrBadRequest, fmt.Sprintf("bad cache.chat.set request: %v", err))
		}
	}
	if err := s.songCache().SetCacheChatID(body.ChatID); err != nil {
		return nil, uds.NewHandlerError(uds.ErrInternal, err.Error())
	}
	return map[string]any{"cache_chat_id": body.ChatID}, nil
}

func (s *Service) handleCacheChatGet(_ context.Context, _ uds.Request) (any, error) {
	return map[string]any{"cache_chat_id": s.songCache().CacheChatID()}, nil
}

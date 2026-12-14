package download

// Download semaphore + in-flight dedup + crash journal
// (TODO1 group C; deepE E1/E2, source: music-bot flows/state.py
// semaphore(1)+in-flight set, flows/downloads.py duplicate =
// "Already queued", journal.py crash ledger).
//
// E1: jobs were unbounded goroutines writing into one shared dest
// dir, and failure cleanup deleted every file created since a
// shared-dir snapshot — including a concurrent job's finished
// file. Now: a bounded semaphore (PARLAY_DOWNLOAD_CONCURRENCY,
// default 2 — Parlay serves many chats, music-bot's 1 was for one
// library; the bound, not the exact number, is the port), an
// in-flight set keyed kind+chat+title (duplicate returns the
// existing run as already_queued), and a per-job dest subdir
// (<dest>/.jobs/<run_id>) so failure cleanup can only ever delete
// that job's own files. Single finished files are moved back up
// to the shared dest by finishFile.
//
// E2: every accepted job's intent (action + payload + chat) is
// journaled in the store before it runs and removed when its
// terminal outcome is known. A crash/restart leaves the entry;
// Register re-issues it async, bumping the attempt counter
// BEFORE the resume runs (cap 2 — a request that keeps killing
// the backend must not become a crash loop). User-cancel clears
// the entry (terminal outcome); shutdown keeps it. Resumed/async
// outcomes reach the user via DownloadReady / DownloadFailed
// events. Journal I/O fails open: persistence must never block a
// download.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/store"
	"parlay/backend-go/internal/uds"
)

// maxResumeAttempts caps journal resumes (journal.py
// MAX_RESUME_ATTEMPTS).
const maxResumeAttempts = 2

// downloadConcurrency reads PARLAY_DOWNLOAD_CONCURRENCY (default
// 2, floor 1).
func downloadConcurrency() int {
	if v := strings.TrimSpace(os.Getenv("PARLAY_DOWNLOAD_CONCURRENCY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			return n
		}
	}
	return 2
}

// jobGate is the semaphore + in-flight set.
type jobGate struct {
	sem      chan struct{}
	mu       sync.Mutex
	inflight map[string]string // key -> run_id
}

func newJobGate() *jobGate {
	return &jobGate{
		sem:      make(chan struct{}, downloadConcurrency()),
		inflight: map[string]string{},
	}
}

// claim registers key for runID; false + existing run id when the
// same job is already in flight.
func (g *jobGate) claim(key, runID string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if existing, ok := g.inflight[key]; ok {
		return existing, false
	}
	g.inflight[key] = runID
	return "", true
}

func (g *jobGate) release(key string) {
	g.mu.Lock()
	delete(g.inflight, key)
	g.mu.Unlock()
}

// acquire takes a semaphore slot or fails on ctx cancel (queued
// job cancelled before it started).
func (g *jobGate) acquire(ctx context.Context) error {
	select {
	case g.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *jobGate) done() { <-g.sem }

// inflightKey is the dedup identity: same kind, same chat, same
// normalised title/query.
func inflightKey(kind string, chatID int64, title string) string {
	return kind + "|" + strconv.FormatInt(chatID, 10) + "|" +
		strings.ToLower(strings.Join(strings.Fields(title), " "))
}

// --- crash journal ---------------------------------------------------

// journalEntry is one accepted download's persisted intent.
type journalEntry struct {
	Key           string          `json:"key"`
	Action        string          `json:"action"`
	Payload       json.RawMessage `json:"payload"`
	ChatID        int64           `json:"chat_id"`
	Title         string          `json:"title"`
	Attempts      int             `json:"attempts"`
	RequestedAt   int64           `json:"requested_at"`
	ClientRunID   string          `json:"client_run_id,omitempty"`
	StatusMessage int64           `json:"status_message_id,omitempty"`
}

// journal is the fail-open crash ledger over the store KV bucket.
// A nil store keeps entries in memory only (tests / no-store).
type journal struct {
	st  *store.Store
	mu  sync.Mutex
	mem map[string]journalEntry
}

func newJournal(st *store.Store) *journal {
	return &journal{st: st, mem: map[string]journalEntry{}}
}

// add records intent. Re-adding an existing key preserves the
// attempt count (a resume re-issues through runJob, which adds
// again — the bumped counter must survive that).
func (j *journal) add(e journalEntry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if existing, ok := j.getLocked(e.Key); ok && existing.Attempts > e.Attempts {
		e.Attempts = existing.Attempts
	}
	if e.RequestedAt == 0 {
		e.RequestedAt = time.Now().Unix()
	}
	j.mem[e.Key] = e
	if j.st == nil {
		return
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	if err := j.st.KVPut(store.BucketDownloadJournal, e.Key, raw); err != nil {
		log.Printf("download: journal add failed (continuing without): %v", err)
	}
}

func (j *journal) getLocked(key string) (journalEntry, bool) {
	if e, ok := j.mem[key]; ok {
		return e, true
	}
	if j.st == nil {
		return journalEntry{}, false
	}
	raw, found, err := j.st.KVGet(store.BucketDownloadJournal, key)
	if err != nil || !found {
		return journalEntry{}, false
	}
	var e journalEntry
	if json.Unmarshal(raw, &e) != nil {
		return journalEntry{}, false
	}
	return e, true
}

// remove drops the entry once the outcome is known (success,
// failure, or user-cancel — all terminal).
func (j *journal) remove(key string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.mem, key)
	if j.st != nil {
		_ = j.st.KVDelete(store.BucketDownloadJournal, key)
	}
}

// list returns every journaled entry, oldest first. Corrupt
// entries are discarded (fail open).
func (j *journal) list() []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	byKey := map[string]journalEntry{}
	if j.st != nil {
		if all, err := j.st.KVList(store.BucketDownloadJournal); err == nil {
			for k, raw := range all {
				var e journalEntry
				if json.Unmarshal(raw, &e) == nil && e.Action != "" {
					byKey[k] = e
				}
			}
		}
	}
	for k, e := range j.mem {
		byKey[k] = e
	}
	out := make([]journalEntry, 0, len(byKey))
	for _, e := range byKey {
		out = append(out, e)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].RequestedAt < out[k].RequestedAt })
	return out
}

// bumpAttempts persists the incremented resume counter BEFORE the
// resume runs, so a crash during the resume still counts.
func (j *journal) bumpAttempts(e journalEntry) journalEntry {
	e.Attempts++
	j.add(e)
	return e
}

// resumeJournal re-issues journaled downloads after a restart
// (music-bot bot._resume_pending): attempt-capped, async, with
// the outcome delivered via DownloadReady/DownloadFailed events.
// Entries over the cap are dropped with a failure event so the
// user still gets an outcome.
func (s *Service) resumeJournal() {
	if s.journal == nil {
		return
	}
	for _, e := range s.journal.list() {
		handler, ok := s.handlers[e.Action]
		if !ok {
			log.Printf("download: journal entry %q has unknown action %q; dropping", e.Key, e.Action)
			s.journal.remove(e.Key)
			continue
		}
		if e.Attempts >= maxResumeAttempts {
			log.Printf("download: journal entry %q exceeded %d resume attempts; dropping with failure outcome", e.Key, maxResumeAttempts)
			s.journal.remove(e.Key)
			s.emitDownloadOutcome(e.ChatID, "", e.Title, "", fmt.Errorf("download did not survive %d restarts; giving up", maxResumeAttempts))
			continue
		}
		e = s.journal.bumpAttempts(e)
		// Re-issue async: the original caller is gone.
		payload := map[string]any{}
		_ = json.Unmarshal(e.Payload, &payload)
		payload["async"] = true
		raw, _ := json.Marshal(payload)
		req := uds.Request{Payload: raw, ChatID: e.ChatID, HasChatID: e.ChatID != 0}
		log.Printf("download: resuming journaled %s %q (attempt %d)", e.Action, e.Title, e.Attempts)
		go func() {
			if _, err := handler(context.Background(), req); err != nil {
				log.Printf("download: resume of %q failed: %v", e.Title, err)
			}
		}()
	}
}

// emitDownloadOutcome delivers an async/resumed download outcome
// to the core (DownloadReady on success, DownloadFailed on
// failure). Sync downloads never emit — the POST response already
// carries the result.
func (s *Service) emitDownloadOutcome(chatID int64, runID, title, filePath string, err error) {
	if s.deps == nil || s.deps.Server == nil {
		return
	}
	if err != nil {
		s.deps.Server.Emit("DownloadFailed", chatID, map[string]any{
			"run_id": runID, "title": title, "chat_id": chatID,
			"error": humanizeFailure(err),
		})
		return
	}
	s.deps.Server.Emit("DownloadReady", chatID, map[string]any{
		"run_id": runID, "file_path": filePath, "title": title, "chat_id": chatID,
	})
}

// jobDestDir is the per-job dest subdir under the shared dest.
func jobDestDir(dest, runID string) string {
	return filepath.Join(dest, ".jobs", runID)
}

// moveOutOfJobDir moves a finished single file from its job dir
// back to the shared dest, disambiguating collisions with the
// track id. Returns the final path (unchanged when not in a job
// dir or the move fails — the file still exists either way).
func moveOutOfJobDir(path, trackID string) string {
	dir := filepath.Dir(path)
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != ".jobs" {
		return path
	}
	dest := filepath.Dir(parent)
	dst := filepath.Join(dest, filepath.Base(path))
	if dst == path {
		return path
	}
	if _, err := os.Stat(dst); err == nil {
		ext := filepath.Ext(dst)
		base := strings.TrimSuffix(filepath.Base(dst), ext)
		dst = filepath.Join(dest, base+" ["+trackID+"]"+ext)
	}
	if err := os.Rename(path, dst); err != nil {
		return path
	}
	return dst
}

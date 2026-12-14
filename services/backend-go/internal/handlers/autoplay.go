package handlers

// Autoplay candidate prefetch buffer (deep audit A 9.1, NoxBeats
// autoplay.cpp:15-18,327-442): keep 6 ready candidates per chat,
// refill in the background when the buffer drops below 2 (on
// every track start), single-flight fill per chat, a human pick
// invalidates the buffer, and pop-time dedup re-checks the
// exclude set. Before this, the pick ran synchronously at queue
// drain — the full pick+resolve latency landed in silence, and a
// failed pick killed the chain.

import (
	"context"
	"sync"
	"time"

	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/room"
)

const (
	autoplayBufferSize  = 6
	autoplayRefillBelow = 2
	// autoplayFillWait bounds how long a pick waits for an
	// in-flight background fill before filling directly
	// (NoxBeats fetch wait 25s, then direct fill retry once).
	autoplayFillWait = 25 * time.Second
	autoplayFillTTL  = 60 * time.Second
)

// autoplayFetch fetches up to want ready (resolved, filtered)
// candidates for req.
type autoplayFetch func(ctx context.Context, req room.PickRequest, want int) ([]model.Track, error)

type autoplayChat struct {
	tracks  []model.Track
	filling bool
	done    chan struct{}
	gen     uint64
	lang    string
	mood    string
	pending *room.PickRequest
}

type autoplayBuffer struct {
	mu    sync.Mutex
	chats map[int64]*autoplayChat
	fetch autoplayFetch
	warm  func(model.Track)
}

func newAutoplayBuffer(fetch autoplayFetch, warm func(model.Track)) *autoplayBuffer {
	return &autoplayBuffer{chats: map[int64]*autoplayChat{}, fetch: fetch, warm: warm}
}

func (b *autoplayBuffer) stateLocked(chatID int64) *autoplayChat {
	st, ok := b.chats[chatID]
	if !ok {
		st = &autoplayChat{}
		b.chats[chatID] = st
	}
	return st
}

// checkPrefsLocked drops buffered candidates picked under
// different lang/mood settings.
func (b *autoplayBuffer) checkPrefsLocked(st *autoplayChat, req room.PickRequest) {
	if st.lang != req.Lang || st.mood != req.Mood {
		st.lang, st.mood = req.Lang, req.Mood
		st.tracks = nil
		st.gen++
		st.pending = nil
	}
}

// Invalidate drops a chat's buffered candidates: a human pick
// (play/queue/stop/previous) makes the seed stale. An in-flight
// fill is discarded on completion via the generation bump.
func (b *autoplayBuffer) Invalidate(chatID int64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.stateLocked(chatID)
	st.tracks = nil
	st.pending = nil
	st.gen++
}

// Refill tops the buffer up in the background when it holds
// fewer than autoplayRefillBelow candidates. Called on every
// track start. Single-flight: a refill requested during a fill
// is remembered and run when the fill lands.
func (b *autoplayBuffer) Refill(req room.PickRequest) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.stateLocked(req.ChatID)
	b.checkPrefsLocked(st, req)
	if len(st.tracks) >= autoplayRefillBelow {
		return
	}
	if st.filling {
		cp := req
		st.pending = &cp
		return
	}
	b.startFillLocked(st, req)
}

// startFillLocked launches one background fill. Caller holds mu.
func (b *autoplayBuffer) startFillLocked(st *autoplayChat, req room.PickRequest) {
	want := autoplayBufferSize - len(st.tracks)
	if want <= 0 {
		return
	}
	st.filling = true
	st.done = make(chan struct{})
	gen := st.gen
	done := st.done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), autoplayFillTTL)
		defer cancel()
		tracks, _ := b.fetch(ctx, req, want)
		b.mu.Lock()
		defer b.mu.Unlock()
		if st.gen == gen {
			b.appendLocked(st, tracks)
		}
		st.filling = false
		close(done)
		if st.pending != nil {
			pending := *st.pending
			st.pending = nil
			if len(st.tracks) < autoplayRefillBelow {
				b.startFillLocked(st, pending)
			}
		}
	}()
}

// appendLocked adds fetched candidates, deduped against what is
// already buffered, and warms the front candidate's audio cache.
func (b *autoplayBuffer) appendLocked(st *autoplayChat, tracks []model.Track) {
	seen := map[string]bool{}
	for _, t := range st.tracks {
		seen[t.ID] = true
	}
	for _, t := range tracks {
		if t.ID == "" || seen[t.ID] || len(st.tracks) >= autoplayBufferSize {
			continue
		}
		seen[t.ID] = true
		st.tracks = append(st.tracks, t)
	}
	if b.warm != nil && len(st.tracks) > 0 {
		b.warm(st.tracks[0])
	}
}

// Pick is the room.Picker: pop the front valid candidate,
// refilling in the background below the threshold. With an
// empty buffer it waits for an in-flight fill, then fills
// synchronously once. A zero Track with nil error means no
// candidate survived the filters.
func (b *autoplayBuffer) Pick(ctx context.Context, req room.PickRequest) (model.Track, error) {
	waits := 0
	for {
		b.mu.Lock()
		st := b.stateLocked(req.ChatID)
		b.checkPrefsLocked(st, req)
		// Pop-time dedup/filter recheck against THIS request:
		// buffered candidates may have been queued or played
		// since they were fetched.
		for len(st.tracks) > 0 {
			cand := st.tracks[0]
			st.tracks = st.tracks[1:]
			if !autoplayCandidateOK(cand, req, nil) {
				continue
			}
			if len(st.tracks) < autoplayRefillBelow {
				next := req
				next.Last = cand
				next.Exclude = map[string]bool{}
				for id := range req.Exclude {
					next.Exclude[id] = true
				}
				next.Exclude[cand.ID] = true
				for _, t := range st.tracks {
					next.Exclude[t.ID] = true
				}
				next.Recent = append(append([]model.Track{}, req.Recent...), cand)
				if st.filling {
					cp := next
					st.pending = &cp
				} else {
					b.startFillLocked(st, next)
				}
			}
			b.mu.Unlock()
			return cand, nil
		}
		if st.filling && waits < 2 {
			done := st.done
			b.mu.Unlock()
			waits++
			timer := time.NewTimer(autoplayFillWait)
			select {
			case <-done:
				timer.Stop()
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return model.Track{}, ctx.Err()
			}
			continue
		}
		if st.filling {
			// Fill still running after two waits: report no
			// pick rather than stacking a second fill.
			b.mu.Unlock()
			return model.Track{}, nil
		}
		// Direct synchronous fill.
		st.filling = true
		st.done = make(chan struct{})
		done := st.done
		gen := st.gen
		b.mu.Unlock()
		tracks, err := b.fetch(ctx, req, autoplayBufferSize)
		b.mu.Lock()
		if st.gen == gen {
			b.appendLocked(st, tracks)
		}
		st.filling = false
		close(done)
		empty := len(st.tracks) == 0
		b.mu.Unlock()
		if empty {
			if err != nil {
				return model.Track{}, err
			}
			return model.Track{}, nil
		}
		// Loop once to pop from the fresh fill.
	}
}

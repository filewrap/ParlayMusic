// Package pushgate is the single recommendation-push surface
// policy (unification step 7, closing the step-6 merge gap).
//
// Two hourly rankers can push to the same user: Compass
// (CompassDelivery, top of the hour) and Parlay-ML (RecReady,
// hourly at :10). Without coordination an opted-in user gets two
// recommendation cards ten minutes apart, every hour.
//
// Policy: one recommendation push per user per cooldown window
// (default 45 min, PARLAY_PUSH_COOLDOWN_MINUTES; 0 disables the
// gate). First push in the window wins; the other surface's push
// for that user is suppressed and logged, never queued (a stale
// hourly card delivered late is worse than none — the next hour
// re-ranks from fresh state). Users opted into only one surface
// are unaffected. On-demand surfaces (/mood, /compass, Mini App
// picks) are user-initiated and never gated.
//
// The gate lives in backend-go because both push paths already
// funnel through it (ml broker for RecReady, compass broker for
// CompassDelivery) — ml-python keeps its own opt-in/quiet-hours
// rules; this gate only arbitrates between surfaces. State is
// in-memory: a backend restart resets the window, which can at
// worst allow one extra push in that hour.
package pushgate

import (
	"os"
	"strconv"
	"sync"
	"time"
)

// DefaultCooldown is the shared per-user window between
// recommendation pushes from any surface.
const DefaultCooldown = 45 * time.Minute

// Gate arbitrates recommendation pushes per user.
type Gate struct {
	mu       sync.Mutex
	cooldown time.Duration
	now      func() time.Time
	last     map[int64]pushRecord
}

type pushRecord struct {
	at      time.Time
	surface string
}

// New builds a gate with an explicit cooldown (<=0 disables).
func New(cooldown time.Duration) *Gate {
	return &Gate{cooldown: cooldown, now: time.Now, last: map[int64]pushRecord{}}
}

var (
	sharedOnce sync.Once
	shared     *Gate
)

// Shared is the process-wide gate both brokers use; cooldown from
// PARLAY_PUSH_COOLDOWN_MINUTES (default 45, 0 disables).
func Shared() *Gate {
	sharedOnce.Do(func() {
		cooldown := DefaultCooldown
		if v := os.Getenv("PARLAY_PUSH_COOLDOWN_MINUTES"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				cooldown = time.Duration(n) * time.Minute
			}
		}
		shared = New(cooldown)
	})
	return shared
}

// TryPush claims the user's push window for surface ("compass" |
// "ml"). It returns false when another push already claimed the
// window; the caller suppresses (and logs) its card. A claimed
// window is recorded even if the later send fails — retrying the
// other surface minutes later would still be a second card.
func (g *Gate) TryPush(userID int64, surface string) bool {
	if g == nil || g.cooldown <= 0 || userID == 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if rec, ok := g.last[userID]; ok && now.Sub(rec.at) < g.cooldown {
		return false
	}
	g.last[userID] = pushRecord{at: now, surface: surface}
	// Opportunistic prune so the map stays bounded by active users.
	if len(g.last) > 4096 {
		for id, rec := range g.last {
			if now.Sub(rec.at) >= g.cooldown {
				delete(g.last, id)
			}
		}
	}
	return true
}

// LastSurface reports which surface last pushed to the user and
// when (diagnostics/tests).
func (g *Gate) LastSurface(userID int64) (string, time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rec, ok := g.last[userID]
	return rec.surface, rec.at, ok
}

package voice

// Assistant pool (TODO1-B). Ported mechanism: TgMusicBot
// internal/calls/{assistant,playback,membership}.go — per-chat
// sticky assignment, tried-set failover to the next untried
// assistant, eviction of the bad account, /clearass (drop all
// assignments) and /leaveall (assistants leave inactive chats;
// the dialog walk itself lives in the core, which owns the
// TDLib sessions — here LeaveAllCalls leaves every live call).
// NoxBeats caps the pool at 10; so does this.

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// MaxAssistants caps the pool (NoxBeats config: <=10 assistants).
const MaxAssistants = 10

// EvictTTL is how long a Rotate-evicted assistant stays out of
// rotation when the error carries no flood wait of its own. The
// old registry evicted permanently for the process lifetime, so
// one transient rotate error killed the only assistant forever
// (deep-audit R2).
const EvictTTL = 10 * time.Minute

type joinCall struct {
	done        chan struct{}
	groupCallID int64
	err         error
}

// RegisterAssistant adds id to the pool. Returns false when the
// pool is full (MaxAssistants), the id is blank, or it is
// already registered.
func (m *Manager) RegisterAssistant(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	for _, a := range m.assistants {
		if a.ID == id {
			return false
		}
	}
	if len(m.assistants) >= MaxAssistants {
		log.Printf("voice: assistant pool full (%d); refusing %q", MaxAssistants, id)
		return false
	}
	m.assistants = append(m.assistants, Assistant{ID: id})
	return true
}

// RegisterAssistantPool registers assistant-2..assistant-(n+1)
// for n extra core sessions (TD_ASSISTANT_SESSION_DIRS count),
// capped at MaxAssistants total. Returns the pool size.
func (m *Manager) RegisterAssistantPool(extra int) int {
	for i := 0; i < extra; i++ {
		if !m.RegisterAssistant(fmt.Sprintf("assistant-%d", i+2)) {
			break
		}
	}
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	return len(m.assistants)
}

// expireEvictionsLocked un-evicts assistants whose TTL elapsed.
// Caller holds assistantMu.
func (m *Manager) expireEvictionsLocked() {
	now := m.now()
	for i := range m.assistants {
		a := &m.assistants[i]
		if a.Evicted && !a.EvictedUntil.IsZero() && !now.Before(a.EvictedUntil) {
			log.Printf("voice: assistant %q eviction expired; back in rotation", a.ID)
			a.Evicted = false
			a.EvictReason = ""
			a.EvictedUntil = time.Time{}
		}
	}
}

// Assistants returns a snapshot of the pool (evictions expired).
func (m *Manager) Assistants() []Assistant {
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	m.expireEvictionsLocked()
	return append([]Assistant(nil), m.assistants...)
}

// HealthyAssistants returns non-evicted assistant ids, registry order.
func (m *Manager) HealthyAssistants() []string {
	var out []string
	for _, a := range m.Assistants() {
		if !a.Evicted {
			out = append(out, a.ID)
		}
	}
	return out
}

// CurrentAssistantID returns the first healthy assistant, or "".
func (m *Manager) CurrentAssistantID() string {
	if h := m.HealthyAssistants(); len(h) > 0 {
		return h[0]
	}
	return ""
}

// pickAssistant chooses the assistant for one join attempt:
// the chat's sticky assignment when healthy and untried, else
// the least-recently-used healthy untried assistant. The pick
// becomes the chat's assignment. "" when none is available.
func (m *Manager) pickAssistant(chatID int64, tried map[string]bool) string {
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	m.expireEvictionsLocked()
	healthy := map[string]bool{}
	for _, a := range m.assistants {
		if !a.Evicted && !tried[a.ID] {
			healthy[a.ID] = true
		}
	}
	if len(healthy) == 0 {
		return ""
	}
	if id, ok := m.assignments[chatID]; ok && healthy[id] {
		return id
	}
	cands := make([]Assistant, 0, len(healthy))
	for _, a := range m.assistants {
		if healthy[a.ID] {
			cands = append(cands, a)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].LastUsed.Equal(cands[j].LastUsed) {
			return cands[i].LastUsed.Before(cands[j].LastUsed)
		}
		return cands[i].Joins < cands[j].Joins
	})
	id := cands[0].ID
	if chatID != 0 {
		m.assignments[chatID] = id
	}
	return id
}

// AssistantForChat returns the chat's sticky assignment ("" if none).
func (m *Manager) AssistantForChat(chatID int64) string {
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	return m.assignments[chatID]
}

func (m *Manager) noteAssistantUsed(id string) {
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	for i := range m.assistants {
		if m.assistants[i].ID == id {
			m.assistants[i].LastUsed = m.now()
			m.assistants[i].Joins++
		}
	}
}

// EvictAssistant marks id out of rotation for ttl (EvictTTL when
// ttl<=0). Chats assigned to it lose the assignment so their
// next join re-picks. Returns whether an entry was evicted.
func (m *Manager) EvictAssistant(id, reason string, ttl ...time.Duration) bool {
	d := EvictTTL
	if len(ttl) > 0 && ttl[0] > 0 {
		d = ttl[0]
	}
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	for i := range m.assistants {
		if m.assistants[i].ID == id && !m.assistants[i].Evicted {
			m.assistants[i].Evicted = true
			m.assistants[i].EvictReason = reason
			m.assistants[i].EvictedUntil = m.now().Add(d)
			for chat, aid := range m.assignments {
				if aid == id {
					delete(m.assignments, chat)
				}
			}
			log.Printf("voice: assistant %q evicted for %s: %s", id, d, reason)
			return true
		}
	}
	return false
}

// EvictCurrentAssistant evicts the first healthy assistant.
func (m *Manager) EvictCurrentAssistant(reason string) string {
	id := m.CurrentAssistantID()
	if id == "" {
		return ""
	}
	m.EvictAssistant(id, reason)
	return id
}

// ClearAssistants is /clearass backend half: drop every per-chat
// assignment and clear all evictions, so the next join in each
// chat re-picks from the full pool. Returns assignments dropped.
func (m *Manager) ClearAssistants() int {
	m.assistantMu.Lock()
	defer m.assistantMu.Unlock()
	n := len(m.assignments)
	m.assignments = map[int64]string{}
	for i := range m.assistants {
		m.assistants[i].Evicted = false
		m.assistants[i].EvictReason = ""
		m.assistants[i].EvictedUntil = time.Time{}
	}
	log.Printf("voice: clearass: dropped %d assignments, evictions cleared", n)
	return n
}

// LeaveAllCalls stops every live call (each Stop leaves its
// group call via the routed assistant) and drops assignments.
// The core /leaveall additionally walks assistant dialogs.
// Returns calls stopped.
func (m *Manager) LeaveAllCalls() int {
	ids := m.ChatIDs()
	for _, id := range ids {
		_ = m.Stop(id)
	}
	m.assistantMu.Lock()
	m.assignments = map[int64]string{}
	m.assistantMu.Unlock()
	return len(ids)
}

// evictTTLFor derives the eviction TTL from a Rotate error: a
// parsed flood wait (FLOOD_WAIT_n / FLOOD_PREMIUM_WAIT_n) wins,
// CHANNELS_TOO_MUCH gets longer (the account must shed chats),
// else EvictTTL.
func evictTTLFor(err error) time.Duration {
	if err == nil {
		return EvictTTL
	}
	msg := strings.ToUpper(err.Error())
	if secs, ok := parseFloodWait(msg); ok && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d < time.Minute {
			d = time.Minute
		}
		if d > 24*time.Hour {
			d = 24 * time.Hour
		}
		return d
	}
	if strings.Contains(msg, "CHANNELS_TOO_MUCH") {
		return 30 * time.Minute
	}
	return EvictTTL
}

// MarkCallConnectionFailed records a transport-drop failure on
// the chat's call (the state dispatchConnectionChange leaves);
// exported as a seam for handler reconnect tests.
func (m *Manager) MarkCallConnectionFailed(chatID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, ok := m.calls[chatID]
	if !ok {
		call = &Call{ChatID: chatID}
		m.calls[chatID] = call
	}
	call.State = StateFailed
	call.FailedStage = "connection"
	call.FailedReason = "connection failed"
}

// EvictAssistantForChat evicts the assistant that joined
// chatID's call (falling back to the first healthy one).
func (m *Manager) EvictAssistantForChat(chatID int64, reason string) string {
	m.mu.Lock()
	id := ""
	if call, ok := m.calls[chatID]; ok {
		id = call.AssistantID
	}
	if id == "" {
		id = m.assignments[chatID]
	}
	m.mu.Unlock()
	if id != "" && m.EvictAssistant(id, reason) {
		return id
	}
	return m.EvictCurrentAssistant(reason)
}

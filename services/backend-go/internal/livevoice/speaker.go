package livevoice

import (
	"strconv"
	"sync"
)

// Speaker detection (audio/rawcall.py): each participant carries
// a source (its audio SSRC); each inbound frame carries a
// matching ssrc, so mapping the two identifies the active
// speaker. The core feeds participant updates (TDLib
// updateGroupCallParticipant on the assistant session) over
// livevoice.participant; the backend's ntgcalls frames callback
// reports the SSRC of every inbound frame batch.

// Participant is one known call participant.
type Participant struct {
	UserID        int64
	Name          string
	AudioSourceID int64 // SSRC; 0 when unknown
}

// SpeakerTracker maps SSRCs to participants and reports active
// speaker changes.
type SpeakerTracker struct {
	mu          sync.Mutex
	bySSRC      map[int64]int64 // ssrc -> user id
	byUser      map[int64]Participant
	active      int64 // user id of the active speaker, 0 = none
	onSpeaker   func(userID int64, name string)
	onJoinLeave func(action string, p Participant)
}

// NewSpeakerTracker builds an empty tracker. onSpeaker fires
// when the active speaker changes to a known participant;
// onJoinLeave fires on joined/left transitions. Either may be
// nil.
func NewSpeakerTracker(onSpeaker func(userID int64, name string), onJoinLeave func(action string, p Participant)) *SpeakerTracker {
	return &SpeakerTracker{
		bySSRC:      map[int64]int64{},
		byUser:      map[int64]Participant{},
		onSpeaker:   onSpeaker,
		onJoinLeave: onJoinLeave,
	}
}

// SetCallbacks replaces the callbacks (the service wires them
// after construction).
func (t *SpeakerTracker) SetCallbacks(onSpeaker func(userID int64, name string), onJoinLeave func(action string, p Participant)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onSpeaker = onSpeaker
	t.onJoinLeave = onJoinLeave
}

// ParticipantUpdate records one participant transition. action
// is "joined", "left" or "updated". A joined/updated record
// learns the SSRC mapping; a left record drops it.
func (t *SpeakerTracker) ParticipantUpdate(action string, p Participant) {
	t.mu.Lock()
	_, known := t.byUser[p.UserID]
	switch action {
	case "left":
		if old, ok := t.byUser[p.UserID]; ok && old.AudioSourceID != 0 {
			delete(t.bySSRC, old.AudioSourceID)
		}
		if p.AudioSourceID != 0 {
			delete(t.bySSRC, p.AudioSourceID)
		}
		delete(t.byUser, p.UserID)
		if t.active == p.UserID {
			t.active = 0
		}
	default: // joined | updated
		if old, ok := t.byUser[p.UserID]; ok && old.AudioSourceID != 0 && old.AudioSourceID != p.AudioSourceID {
			delete(t.bySSRC, old.AudioSourceID)
		}
		if p.Name == "" {
			if old, ok := t.byUser[p.UserID]; ok {
				p.Name = old.Name
			}
		}
		t.byUser[p.UserID] = p
		if p.AudioSourceID != 0 {
			t.bySSRC[p.AudioSourceID] = p.UserID
		}
	}
	cb := t.onJoinLeave
	t.mu.Unlock()
	// Join notices only for a genuinely new participant, leave
	// notices only for one we knew — an "updated" refresh (SSRC
	// learned, speaking flag) is not a join.
	if cb == nil {
		return
	}
	if action == "joined" && !known {
		cb("joined", p)
	} else if action == "left" && known {
		cb("left", p)
	}
}

// NoteFrameSSRC reports the SSRC of an inbound frame batch. When
// it maps to a known participant other than the current active
// speaker, the active speaker changes and onSpeaker fires.
func (t *SpeakerTracker) NoteFrameSSRC(ssrc int64) {
	if ssrc == 0 {
		return
	}
	t.mu.Lock()
	userID, ok := t.bySSRC[ssrc]
	if !ok || userID == t.active {
		t.mu.Unlock()
		return
	}
	t.active = userID
	name := t.byUser[userID].Name
	cb := t.onSpeaker
	t.mu.Unlock()
	if cb != nil {
		cb(userID, name)
	}
}

// NoteSpeaking records an is_speaking transition from the core
// (groupCallParticipant.is_speaking): a second, SSRC-independent
// speaker signal. Only a speaking=true for a known participant
// changes the active speaker.
func (t *SpeakerTracker) NoteSpeaking(userID int64, speaking bool) {
	if !speaking {
		return
	}
	t.mu.Lock()
	p, ok := t.byUser[userID]
	if !ok || userID == t.active {
		t.mu.Unlock()
		return
	}
	t.active = userID
	cb := t.onSpeaker
	t.mu.Unlock()
	if cb != nil {
		cb(userID, p.Name)
	}
}

// Participants returns the known roster.
func (t *SpeakerTracker) Participants() []Participant {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Participant, 0, len(t.byUser))
	for _, p := range t.byUser {
		out = append(out, p)
	}
	return out
}

// ParticipantNames returns display names for the roster (the
// bare id when no name is known).
func (t *SpeakerTracker) ParticipantNames() []string {
	parts := t.Participants()
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, displayName(p))
	}
	return names
}

// ActiveSpeaker returns the active speaker's display name, or ""
// when none is known.
func (t *SpeakerTracker) ActiveSpeaker() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == 0 {
		return ""
	}
	p, ok := t.byUser[t.active]
	if !ok {
		return ""
	}
	return displayName(p)
}

func displayName(p Participant) string {
	if p.Name != "" {
		return p.Name
	}
	return strconv.FormatInt(p.UserID, 10)
}


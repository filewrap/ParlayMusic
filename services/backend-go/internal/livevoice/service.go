package livevoice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Per-chat live-voice service: the app.py/runtime.py wiring of
// Parlay, landed in the backend. One chatSession per chat that
// has ever engaged or reported participants; the bridge +
// arbiter + AI producer are built per engage and torn down on
// leave/loss, while the participant roster and the persisted
// persona/transport picks survive across sessions.
//
// Arbiter vs music: the music feed is the second producer. Its
// Pause freezes the room clock and gates the DSP feed (the
// adapter in handlers); its Resume unfreezes both. Engaging AI
// acquires the output (music pauses, resumes on leave); a music
// bind while AI holds the output preempts through MusicAcquire
// (AI pauses, its half-played reply is flushed, the provider
// session stays open) and MusicRelease hands the output back
// when music stops or the queue drains.

// Prefs is the persisted per-chat live-voice pick.
type Prefs struct {
	TemplateIndex int    `json:"template_index"`
	Persona       string `json:"persona,omitempty"`
	Transport     string `json:"transport,omitempty"`
}

// CallControl is the voice/music surface the service drives.
// handlers implements it over voice.Manager + room.Manager.
type CallControl interface {
	// EnsureCall joins the voice chat when no call is connected.
	EnsureCall(ctx context.Context, chatID int64) error
	// CallConnected reports a connected call record.
	CallConnected(chatID int64) bool
	SendFrame(chatID int64, frame []byte) error
	SetCapture(chatID int64, enabled bool) error
	Mute(chatID int64) error
	Unmute(chatID int64) error
	// PauseMusic freezes music playback (room clock + feed).
	// A no-op when nothing is playing.
	PauseMusic(chatID int64) error
	// ResumeMusic unfreezes music playback when a track is
	// loaded and the room is not user-paused beyond the live
	// pause.
	ResumeMusic(chatID int64) error
	// MusicLoaded reports a current track in the room.
	MusicLoaded(chatID int64) bool
}

// EventSink receives live-voice state transitions for the core
// (rich card updates, in-call notices). Nil disables events.
type EventSink func(event string, chatID int64, data map[string]any)

// ServiceOptions wires the service's dependencies.
type ServiceOptions struct {
	Config    EnvConfig
	Call      CallControl
	LoadPrefs func(chatID int64) (Prefs, bool, error)
	SavePrefs func(chatID int64, prefs Prefs) error
	Emit      EventSink
	// ProviderFactory builds the provider for one engage.
	// Nil takes the real dual-transport factory; tests inject
	// fakes.
	ProviderFactory func(prefs Prefs, cfg EnvConfig) (VoiceProvider, error)
}

// Status is the livevoice.* response shape (contracts/ipc.json).
type Status struct {
	ChatID              int64    `json:"chat_id"`
	Running             bool     `json:"running"`
	State               string   `json:"state"`
	Configured          bool     `json:"configured"`
	TransportConfigured string   `json:"transport_configured"`
	TransportActive     string   `json:"transport_active"`
	TokenConfigured     bool     `json:"token_configured"`
	APIKeyConfigured    bool     `json:"apikey_configured"`
	Model               string   `json:"model"`
	TemplateIndex       int      `json:"template_index"`
	TemplateLabel       string   `json:"template_label"`
	Voice               string   `json:"voice"`
	PersonaCustom       bool     `json:"persona_custom"`
	Participants        []string `json:"participants"`
	Speaker             string   `json:"speaker"`
	MusicState          string   `json:"music_state"`
	StartedAt           string   `json:"started_at,omitempty"`
	LastError           string   `json:"last_error,omitempty"`
}

// PersonaStatus is the livevoice.persona response shape.
type PersonaStatus struct {
	ChatID        int64           `json:"chat_id"`
	TemplateIndex int             `json:"template_index"`
	TemplateLabel string          `json:"template_label"`
	Voice         string          `json:"voice"`
	Gender        string          `json:"gender"`
	PersonaCustom bool            `json:"persona_custom"`
	Templates     []TemplateEntry `json:"templates"`
	Applies       string          `json:"applies"`
}

// TemplateEntry is one row of the persona pick list.
type TemplateEntry struct {
	Index    int    `json:"index"`
	Label    string `json:"label"`
	Voice    string `json:"voice"`
	Gender   string `json:"gender"`
	Selected bool   `json:"selected"`
}

// musicProducer adapts the music feed to the arbiter contract.
type musicProducer struct {
	chatID  int64
	call    CallControl
	service *Service
}

func (m *musicProducer) Name() string { return "music" }

func (m *musicProducer) Pause() error {
	// Unmute first: the AI reply-end hook may have muted the
	// outgoing stream between turns, and music must not resume
	// into a muted track.
	_ = m.call.Unmute(m.chatID)
	return m.call.PauseMusic(m.chatID)
}

func (m *musicProducer) Resume() error {
	_ = m.call.Unmute(m.chatID)
	return m.call.ResumeMusic(m.chatID)
}

type chatSession struct {
	chatID  int64
	tracker *SpeakerTracker

	bridge  *Bridge
	arbiter *Arbiter
	ai      *AiVoiceProducer
	music   *musicProducer
	// provider is kept for status (transport/model of the
	// running session).
	provider  VoiceProvider
	state     string // idle|joining|running|stopping|failed
	startedAt time.Time
	lastError string
}

// Service owns every chat's live-voice session.
type Service struct {
	opts ServiceOptions

	mu       sync.Mutex
	sessions map[int64]*chatSession
}

// NewService builds the service.
func NewService(opts ServiceOptions) *Service {
	return &Service{opts: opts, sessions: map[int64]*chatSession{}}
}

// Config exposes the env config (configured-ness for handlers).
func (s *Service) Config() EnvConfig { return s.opts.Config }

func (s *Service) session(chatID int64) *chatSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[chatID]
	if !ok {
		sess = &chatSession{chatID: chatID, state: "idle"}
		sess.tracker = NewSpeakerTracker(
			func(userID int64, name string) { s.onSpeaker(chatID, name) },
			func(action string, p Participant) { s.onParticipant(chatID, action, p) },
		)
		s.sessions[chatID] = sess
	}
	return sess
}

func (s *Service) prefs(chatID int64) Prefs {
	prefs := Prefs{TemplateIndex: DefaultTemplateIndex, Transport: s.opts.Config.TransportPref}
	if s.opts.LoadPrefs != nil {
		if stored, ok, err := s.opts.LoadPrefs(chatID); err == nil && ok {
			prefs = stored
		} else if err != nil {
			log.Printf("livevoice: load prefs chat %d: %v", chatID, err)
		}
	}
	if prefs.TemplateIndex < 1 || prefs.TemplateIndex > TemplateCount() {
		prefs.TemplateIndex = DefaultTemplateIndex
	}
	switch prefs.Transport {
	case TransportToken, TransportAPIKey, TransportAuto:
	default:
		prefs.Transport = TransportAuto
	}
	return prefs
}

func (s *Service) savePrefs(chatID int64, prefs Prefs) error {
	if s.opts.SavePrefs == nil {
		return nil
	}
	return s.opts.SavePrefs(chatID, prefs)
}

// buildProvider is the real dual-transport factory: token leg
// primary, API-key leg fallback (order flipped when the
// preference pins apikey; pinned disables open-time fallback).
func (s *Service) buildProvider(prefs Prefs, template VoiceTemplate) (VoiceProvider, error) {
	if s.opts.ProviderFactory != nil {
		return s.opts.ProviderFactory(prefs, s.opts.Config)
	}
	persona := template.Persona
	if strings.TrimSpace(prefs.Persona) != "" {
		persona = strings.TrimSpace(prefs.Persona)
	}
	config := SessionConfiguration{
		Model:             s.opts.Config.Model,
		SystemInstruction: persona + HindiRule,
		Voice:             template.Voice,
		ResponseModality:  ModalityAudio,
	}
	var tokenLeg, apikeyLeg VoiceProvider
	if s.opts.Config.TokenConfigured() {
		source := NewEphemeralTokenSource(s.opts.Config.TokenURL, TokenSourceOptions{TTL: s.opts.Config.TokenTTL})
		tokenLeg = NewTokenSocket(source, config, SocketOptions{})
	}
	if s.opts.Config.APIKeyConfigured() {
		apikeyLeg = NewAPIKeySocket(s.opts.Config.APIKey, config, SocketOptions{})
	}
	switch prefs.Transport {
	case TransportToken:
		if tokenLeg == nil {
			return nil, &ProviderError{Msg: "live-token transport is not configured (set GEMINI_LIVE_TOKEN_URL)"}
		}
		return NewFallbackVoiceProvider(true, tokenLeg, apikeyLeg)
	case TransportAPIKey:
		if apikeyLeg == nil {
			return nil, &ProviderError{Msg: "API-key transport is not configured (set GEMINI_API_KEY or GOOGLE_API_KEY)"}
		}
		return NewFallbackVoiceProvider(true, apikeyLeg, tokenLeg)
	default:
		if tokenLeg == nil && apikeyLeg == nil {
			return nil, &ProviderError{Msg: "AI voice is disabled. Configure GEMINI_LIVE_TOKEN_URL or GEMINI_API_KEY to enable it."}
		}
		return NewFallbackVoiceProvider(false, tokenLeg, apikeyLeg)
	}
}

// Join engages live voice in the chat: join the call when
// needed, acquire the output from music, open the provider
// session, arm capture. Already running is a status return,
// not an error.
func (s *Service) Join(ctx context.Context, chatID int64) (Status, error) {
	sess := s.session(chatID)
	s.mu.Lock()
	if sess.ai != nil && sess.ai.Engaged() {
		s.mu.Unlock()
		return s.Status(chatID), nil
	}
	sess.state = "joining"
	s.mu.Unlock()

	fail := func(err error) (Status, error) {
		s.mu.Lock()
		sess.state = "failed"
		sess.lastError = plainReason(err)
		s.mu.Unlock()
		s.emitState(chatID)
		return s.Status(chatID), err
	}

	if !s.opts.Config.Configured() && s.opts.ProviderFactory == nil {
		return fail(&ProviderError{Msg: "AI voice is disabled. Configure GEMINI_LIVE_TOKEN_URL or GEMINI_API_KEY to enable it."})
	}
	if err := s.opts.Call.EnsureCall(ctx, chatID); err != nil {
		return fail(fmt.Errorf("join voice chat: %w", err))
	}
	prefs := s.prefs(chatID)
	template, err := GetTemplate(prefs.TemplateIndex)
	if err != nil {
		return fail(err)
	}
	provider, err := s.buildProvider(prefs, template)
	if err != nil {
		return fail(err)
	}
	bridge := NewBridge(chatID, s.opts.Call)
	// Share the roster tracker across sessions: participant
	// updates arrive whether or not AI is engaged.
	bridge.tracker = sess.tracker
	arbiter := NewArbiter(bridge)
	music := &musicProducer{chatID: chatID, call: s.opts.Call, service: s}
	// Music is the incumbent producer when a track is loaded:
	// register it as holder (without pausing anything yet) so
	// the AI acquire below pauses it through the arbiter and
	// the leave release resumes it.
	if s.opts.Call.MusicLoaded(chatID) {
		arbiter.holder = music
	}
	ai := NewAiVoiceProducer(provider, bridge, arbiter, SessionHooks{
		OnLoss:       func(reason string) { s.onLoss(chatID, reason) },
		OnSpeaking: func() {
			// In-call "AI is speaking" notice (throttled in
			// the session manager); the status card itself
			// updates on join/leave/error only.
			if s.opts.Emit != nil {
				s.opts.Emit("LiveVoiceSpeaking", chatID, map[string]any{"chat_id": chatID})
			}
		},
		OnReplyStart: func() { bridge.Unmute() },
		OnReplyEnd:   func() { bridge.Mute() },
	})
	bridge.SetGate(func() bool {
		holder := arbiter.Holder()
		return holder != nil && holder.Name() == "ai"
	})
	if err := bridge.Start(); err != nil {
		provider.Close()
		return fail(fmt.Errorf("arm capture: %w", err))
	}
	s.mu.Lock()
	sess.bridge, sess.arbiter, sess.ai, sess.music, sess.provider = bridge, arbiter, ai, music, provider
	s.mu.Unlock()
	if err := ai.Engage(ctx); err != nil {
		bridge.Stop()
		s.mu.Lock()
		sess.bridge, sess.arbiter, sess.ai, sess.music, sess.provider = nil, nil, nil, nil, nil
		s.mu.Unlock()
		return fail(err)
	}
	// Start muted; the reply-start hook unmutes only while the
	// AI speaks (Parlay app.py).
	bridge.Mute()
	s.mu.Lock()
	sess.state = "running"
	sess.startedAt = time.Now()
	sess.lastError = ""
	s.mu.Unlock()
	s.emitState(chatID)
	return s.Status(chatID), nil
}

// Leave disengages live voice: close the provider session,
// release the output (paused music resumes), disarm capture.
// The voice call itself stays joined. Idempotent.
func (s *Service) Leave(chatID int64) Status {
	sess := s.session(chatID)
	s.mu.Lock()
	ai, bridge := sess.ai, sess.bridge
	if ai == nil {
		sess.state = "idle"
		s.mu.Unlock()
		return s.Status(chatID)
	}
	sess.state = "stopping"
	s.mu.Unlock()
	ai.Disengage() // releases the arbiter; music resumes there
	s.mu.Lock()
	arbiter := sess.arbiter
	s.mu.Unlock()
	if arbiter != nil {
		arbiter.Forget(ai)
	}
	if bridge != nil {
		bridge.Unmute()
		bridge.Stop()
	}
	s.mu.Lock()
	sess.bridge, sess.arbiter, sess.ai, sess.music, sess.provider = nil, nil, nil, nil, nil
	sess.state = "idle"
	sess.startedAt = time.Time{}
	s.mu.Unlock()
	s.emitState(chatID)
	return s.Status(chatID)
}

// onLoss is the session-manager loss path: reconcile state and
// tell the core (the operator notice + card). The pipeline has
// already disengaged itself; release the output so music
// resumes.
func (s *Service) onLoss(chatID int64, reason string) {
	sess := s.session(chatID)
	s.mu.Lock()
	ai, bridge, arbiter := sess.ai, sess.bridge, sess.arbiter
	sess.state = "failed"
	sess.lastError = reason
	sess.bridge, sess.arbiter, sess.ai, sess.music, sess.provider = nil, nil, nil, nil, nil
	s.mu.Unlock()
	if ai != nil {
		// Pipeline already closed; this releases the arbiter.
		ai.Disengage()
		if arbiter != nil {
			arbiter.Forget(ai)
		}
	}
	if bridge != nil {
		bridge.Unmute()
		bridge.Stop()
	}
	log.Printf("livevoice: chat %d AI voice stopped after a provider failure: %s", chatID, reason)
	s.emitState(chatID)
}

// MusicAcquire is the arbiter preempt when music starts while
// AI is engaged: music takes the output, AI pauses (reply
// flushed, session stays open). No-op when AI is not engaged
// or music already holds the output. Called from the voice
// manager's stream-bind path, so radio binds preempt too.
func (s *Service) MusicAcquire(chatID int64) {
	sess := s.session(chatID)
	s.mu.Lock()
	arbiter, music, ai := sess.arbiter, sess.music, sess.ai
	s.mu.Unlock()
	if arbiter == nil || music == nil || ai == nil || !ai.Engaged() {
		return
	}
	// Music frozen behind the AI at Join (room clock + feed
	// paused) must unfreeze when it preempts: Acquire alone
	// only pauses the AI, it never resumes the acquirer.
	wasPaused := sameProducer(arbiter.PausedProducer(), music)
	if err := arbiter.Acquire(music); err != nil {
		log.Printf("livevoice: chat %d music preempt: %v", chatID, err)
		return
	}
	if wasPaused {
		if err := music.Resume(); err != nil {
			log.Printf("livevoice: chat %d music resume on preempt: %v", chatID, err)
		}
	}
	s.emitState(chatID)
}

// MusicRelease hands the output back when music stops or the
// queue drains: the paused AI resumes. If a music track is
// still loaded (release while loaded, not a stop/drain), it is
// frozen and parked behind the AI so Leave resumes it instead
// of forgetting it or leaving it playing under the AI.
// No-op otherwise.
func (s *Service) MusicRelease(chatID int64) {
	sess := s.session(chatID)
	s.mu.Lock()
	arbiter, music := sess.arbiter, sess.music
	s.mu.Unlock()
	if arbiter == nil || music == nil {
		return
	}
	if err := arbiter.Release(music); err != nil {
		log.Printf("livevoice: chat %d music release: %v", chatID, err)
		return
	}
	holder := arbiter.Holder()
	if holder != nil && holder.Name() == "ai" &&
		s.opts.Call != nil && s.opts.Call.MusicLoaded(chatID) {
		if err := music.Pause(); err != nil {
			log.Printf("livevoice: chat %d music pause on release: %v", chatID, err)
		} else {
			arbiter.ParkPaused(music)
		}
	}
	s.emitState(chatID)
}

// HoldsOutput reports whether the AI currently holds the call
// output (music is paused behind it). The handlers' resume and
// watchdog paths consult it so they never fight the arbiter.
func (s *Service) HoldsOutput(chatID int64) bool {
	sess := s.session(chatID)
	s.mu.Lock()
	arbiter := sess.arbiter
	s.mu.Unlock()
	if arbiter == nil {
		return false
	}
	holder := arbiter.Holder()
	return holder != nil && holder.Name() == "ai"
}

// Engaged reports whether a live session is running in the chat.
func (s *Service) Engaged(chatID int64) bool {
	sess := s.session(chatID)
	s.mu.Lock()
	ai := sess.ai
	s.mu.Unlock()
	return ai != nil && ai.Engaged()
}

// OnInboundFrame routes one captured frame batch from the
// ntgcalls callback into the chat's bridge (speaker detection +
// capture queue). Frames for chats with no engaged session are
// dropped.
func (s *Service) OnInboundFrame(chatID int64, ssrc int64, pcm []byte) {
	s.mu.Lock()
	sess, ok := s.sessions[chatID]
	var bridge *Bridge
	if ok {
		bridge = sess.bridge
	}
	s.mu.Unlock()
	if bridge == nil {
		return
	}
	bridge.OnInboundFrame(ssrc, pcm)
}

// Participant records one core-fed participant transition and
// injects roster context into a running session.
func (s *Service) Participant(chatID int64, action string, p Participant, speaking *bool) Status {
	sess := s.session(chatID)
	sess.tracker.ParticipantUpdate(action, p)
	if speaking != nil {
		sess.tracker.NoteSpeaking(p.UserID, *speaking)
	}
	return s.Status(chatID)
}

func (s *Service) onSpeaker(chatID int64, name string) {
	sess := s.session(chatID)
	s.mu.Lock()
	ai := sess.ai
	s.mu.Unlock()
	if ai != nil && ai.Engaged() {
		ai.NoteSpeaker(name)
	}
}

func (s *Service) onParticipant(chatID int64, action string, p Participant) {
	sess := s.session(chatID)
	s.mu.Lock()
	ai := sess.ai
	s.mu.Unlock()
	if ai != nil && ai.Engaged() && action == "joined" {
		ai.NoteContext(displayName(p) + " abhi voice chat mein aaye hain.")
	}
	if s.opts.Emit != nil {
		s.opts.Emit("LiveVoiceParticipant", chatID, map[string]any{
			"chat_id": chatID,
			"action":  action,
			"user_id": p.UserID,
			"name":    displayName(p),
		})
	}
	s.emitState(chatID)
}

// Persona reads or sets the per-chat template/persona pick.
// templateIndex nil = read; persona nil = unchanged, empty
// string clears the custom persona.
func (s *Service) Persona(chatID int64, templateIndex *int, persona *string) (PersonaStatus, error) {
	prefs := s.prefs(chatID)
	if templateIndex != nil {
		if _, err := GetTemplate(*templateIndex); err != nil {
			return PersonaStatus{}, err
		}
		prefs.TemplateIndex = *templateIndex
	}
	if persona != nil {
		prefs.Persona = strings.TrimSpace(*persona)
	}
	if templateIndex != nil || persona != nil {
		if err := s.savePrefs(chatID, prefs); err != nil {
			return PersonaStatus{}, fmt.Errorf("save persona pick: %w", err)
		}
	}
	template, _ := GetTemplate(prefs.TemplateIndex)
	entries := make([]TemplateEntry, len(Templates))
	for i, t := range Templates {
		entries[i] = TemplateEntry{
			Index: i + 1, Label: t.Label, Voice: t.Voice, Gender: t.Gender,
			Selected: i+1 == prefs.TemplateIndex,
		}
	}
	applies := "now"
	if s.Engaged(chatID) {
		applies = "next_join"
	}
	return PersonaStatus{
		ChatID:        chatID,
		TemplateIndex: prefs.TemplateIndex,
		TemplateLabel: template.Label,
		Voice:         template.Voice,
		Gender:        template.Gender,
		PersonaCustom: strings.TrimSpace(prefs.Persona) != "",
		Templates:     entries,
		Applies:       applies,
	}, nil
}

// Transport reads or sets the per-chat transport preference.
// Empty transport = read. Applies on the next join.
func (s *Service) Transport(chatID int64, transport string) (Status, error) {
	if transport != "" {
		switch transport {
		case TransportAuto, TransportToken, TransportAPIKey:
		default:
			return Status{}, errors.New("transport must be auto, token or apikey")
		}
		prefs := s.prefs(chatID)
		prefs.Transport = transport
		if err := s.savePrefs(chatID, prefs); err != nil {
			return Status{}, fmt.Errorf("save transport pick: %w", err)
		}
	}
	return s.Status(chatID), nil
}

// Status renders the chat's live-voice status.
func (s *Service) Status(chatID int64) Status {
	sess := s.session(chatID)
	prefs := s.prefs(chatID)
	template, _ := GetTemplate(prefs.TemplateIndex)
	s.mu.Lock()
	state := sess.state
	ai, provider, arbiter := sess.ai, sess.provider, sess.arbiter
	startedAt, lastError := sess.startedAt, sess.lastError
	s.mu.Unlock()
	running := ai != nil && ai.Engaged()
	if running && ai.Speaking() {
		state = "speaking"
	} else if running {
		state = "running"
	} else if state == "running" || state == "speaking" {
		state = "idle"
	}
	transportActive, model := "", s.opts.Config.Model
	if running && provider != nil {
		transportActive = provider.Transport()
		if provider.Model() != "" {
			model = provider.Model()
		}
	}
	musicState := "none"
	if arbiter != nil {
		holder := arbiter.Holder()
		paused := arbiter.PausedProducer()
		switch {
		case holder != nil && holder.Name() == "ai" && paused != nil && paused.Name() == "music":
			musicState = "paused_by_live"
		case holder != nil && holder.Name() == "music" && paused != nil && paused.Name() == "ai":
			musicState = "preempted_ai"
		case holder != nil && holder.Name() == "music":
			musicState = "playing"
		case s.opts.Call != nil && s.opts.Call.MusicLoaded(chatID):
			musicState = "playing"
		}
	} else if s.opts.Call != nil && s.opts.Call.MusicLoaded(chatID) {
		musicState = "playing"
	}
	participants := sess.tracker.ParticipantNames()
	sort.Strings(participants)
	if participants == nil {
		participants = []string{}
	}
	st := Status{
		ChatID:              chatID,
		Running:             running,
		State:               state,
		Configured:          s.opts.Config.Configured(),
		TransportConfigured: prefs.Transport,
		TransportActive:     transportActive,
		TokenConfigured:     s.opts.Config.TokenConfigured(),
		APIKeyConfigured:    s.opts.Config.APIKeyConfigured(),
		Model:               model,
		TemplateIndex:       prefs.TemplateIndex,
		TemplateLabel:       template.Label,
		Voice:               template.Voice,
		PersonaCustom:       strings.TrimSpace(prefs.Persona) != "",
		Participants:        participants,
		Speaker:             sess.tracker.ActiveSpeaker(),
		MusicState:          musicState,
		LastError:           lastError,
	}
	if running && !startedAt.IsZero() {
		st.StartedAt = startedAt.UTC().Format(time.RFC3339)
	}
	return st
}

func (s *Service) emitState(chatID int64) {
	if s.opts.Emit == nil {
		return
	}
	st := s.Status(chatID)
	s.opts.Emit("LiveVoiceState", chatID, map[string]any{
		"chat_id":          chatID,
		"running":          st.Running,
		"state":            st.State,
		"transport_active": st.TransportActive,
		"model":            st.Model,
		"voice":            st.Voice,
		"template_index":   st.TemplateIndex,
		"speaker":          st.Speaker,
		"participants":     st.Participants,
		"music_state":      st.MusicState,
		"last_error":       st.LastError,
	})
}

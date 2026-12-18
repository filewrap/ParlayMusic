package handlers

import (
	"context"
	"log"

	"parlay/backend-go/internal/livevoice"
	"parlay/backend-go/internal/model"
	"parlay/backend-go/internal/uds"
)

// livevoice.* UDS actions (unification step 3): the Gemini Live
// pipeline in internal/livevoice, driven from core /live + /tem.
// Contract: contracts/ipc.json livevoice.join/leave/status/
// persona/transport/participant.
//
// The service is constructed once in New (handlers.go) over the
// shared voice Manager + room Manager + store: the arbiter's
// music producer pauses/resumes the real music feed, capture
// frames arrive through Manager.OnInboundFrame, and a music
// bind preempts the AI through Manager.SetMusicBindHook.

// liveCallControl adapts voice.Manager + room.Manager to
// livevoice.CallControl.
type liveCallControl struct {
	h *Handlers
}

func (c liveCallControl) EnsureCall(ctx context.Context, chatID int64) error {
	return c.h.ensureCall(ctx, chatID)
}

func (c liveCallControl) CallConnected(chatID int64) bool {
	return c.h.hasLiveCall(chatID)
}

func (c liveCallControl) SendFrame(chatID int64, frame []byte) error {
	return c.h.deps.Voice.SendFrame(chatID, frame)
}

func (c liveCallControl) SetCapture(chatID int64, enabled bool) error {
	return c.h.deps.Voice.SetCapture(chatID, enabled)
}

func (c liveCallControl) Mute(chatID int64) error {
	if _, ok := c.h.deps.Voice.Get(chatID); !ok {
		return nil
	}
	_, err := c.h.deps.Voice.Mute(chatID)
	return err
}

func (c liveCallControl) Unmute(chatID int64) error {
	if _, ok := c.h.deps.Voice.Get(chatID); !ok {
		return nil
	}
	_, err := c.h.deps.Voice.Unmute(chatID)
	return err
}

// PauseMusic freezes the room clock and gates the DSP feed.
// Nothing playing is a no-op (the arbiter still records music
// as the paused producer, so a track loaded later binds
// through the preempt path instead).
func (c liveCallControl) PauseMusic(chatID int64) error {
	if _, ok := c.h.rooms.Current(chatID); !ok {
		return nil
	}
	if _, err := c.h.rooms.Pause(chatID); err != nil {
		log.Printf("handlers: livevoice pause room chat %d: %v", chatID, err)
	}
	if _, ok := c.h.deps.Voice.Get(chatID); ok {
		if _, err := c.h.deps.Voice.Pause(chatID); err != nil {
			return err
		}
	}
	return nil
}

// ResumeMusic unfreezes the room clock and the DSP feed. The
// feed resume is skipped when no feed is bound for the current
// track (e.g. music was loaded while AI held the output and
// never bound): the next bind/advance starts it honestly
// instead of claiming playback with no audio behind it.
func (c liveCallControl) ResumeMusic(chatID int64) error {
	current, ok := c.h.rooms.Current(chatID)
	if !ok {
		return nil
	}
	if _, err := c.h.rooms.Resume(chatID); err != nil {
		log.Printf("handlers: livevoice resume room chat %d: %v", chatID, err)
	}
	if feeding, ok := c.h.getFeeding(chatID); ok && feeding == current.ID {
		if _, err := c.h.deps.Voice.Resume(chatID); err != nil {
			return err
		}
	}
	return nil
}

func (c liveCallControl) MusicLoaded(chatID int64) bool {
	_, ok := c.h.rooms.Current(chatID)
	return ok
}

// newLiveVoiceService builds the one live-voice service for
// these handlers and wires its ntgcalls hooks.
func (h *Handlers) newLiveVoiceService() *livevoice.Service {
	fileKey := ""
	if h.deps.Config != nil {
		fileKey = h.deps.Config.Backend.GeminiAPIKey
	}
	svc := livevoice.NewService(livevoice.ServiceOptions{
		Config: livevoice.LoadEnvConfig(fileKey),
		Call:   liveCallControl{h: h},
		LoadPrefs: func(chatID int64) (livevoice.Prefs, bool, error) {
			if h.deps.Store == nil {
				return livevoice.Prefs{}, false, nil
			}
			stored, ok, err := h.deps.Store.GetLiveVoicePrefs(chatID)
			if err != nil || !ok {
				return livevoice.Prefs{}, ok, err
			}
			return livevoice.Prefs{
				TemplateIndex: stored.TemplateIndex,
				Persona:       stored.Persona,
				Transport:     stored.Transport,
			}, true, nil
		},
		SavePrefs: func(chatID int64, prefs livevoice.Prefs) error {
			if h.deps.Store == nil {
				return nil
			}
			return h.deps.Store.PutLiveVoicePrefs(model.LiveVoicePrefs{
				ChatID:        chatID,
				TemplateIndex: prefs.TemplateIndex,
				Persona:       prefs.Persona,
				Transport:     prefs.Transport,
			})
		},
		Emit: func(event string, chatID int64, data map[string]any) {
			if h.deps.Server != nil {
				h.deps.Server.Emit(event, chatID, data)
			}
		},
	})
	// Capture frames (native thread: queue and return) and the
	// music-bind arbiter preempt.
	if h.deps.Voice != nil {
		h.deps.Voice.OnInboundFrame(func(chatID int64, ssrc int64, pcm []byte) {
			svc.OnInboundFrame(chatID, ssrc, pcm)
		})
		h.deps.Voice.SetMusicBindHook(func(chatID int64) {
			svc.MusicAcquire(chatID)
		})
		h.deps.Voice.SetCallStopHook(func(chatID int64) {
			svc.Leave(chatID)
		})
	}
	cfg := svc.Config()
	log.Printf("handlers: live voice configured=%v (token=%v, apikey=%v, model=%s, transport=%s)",
		cfg.Configured(), cfg.TokenConfigured(), cfg.APIKeyConfigured(), cfg.Model, cfg.TransportPref)
	return svc
}

func (h *Handlers) liveJoin(ctx context.Context, req uds.Request) (any, error) {
	chatID, err := h.mustChatID(req)
	if err != nil {
		return nil, err
	}
	h.chatLock(chatID).Lock()
	defer h.chatLock(chatID).Unlock()
	status, err := h.live.Join(ctx, chatID)
	if err != nil {
		return nil, errEngineUnavailable("%v", err)
	}
	return status, nil
}

func (h *Handlers) liveLeave(_ context.Context, req uds.Request) (any, error) {
	chatID, err := h.mustChatID(req)
	if err != nil {
		return nil, err
	}
	h.chatLock(chatID).Lock()
	defer h.chatLock(chatID).Unlock()
	return h.live.Leave(chatID), nil
}

func (h *Handlers) liveStatus(_ context.Context, req uds.Request) (any, error) {
	chatID, err := h.mustChatID(req)
	if err != nil {
		return nil, err
	}
	return h.live.Status(chatID), nil
}

func (h *Handlers) livePersona(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		ChatID        int64   `json:"chat_id"`
		TemplateIndex *int    `json:"template_index"`
		Persona       *string `json:"persona"`
	}
	if err := decodePayload(req, &p); err != nil {
		return nil, err
	}
	chatID, err := chatIDOf(req, p.ChatID)
	if err != nil {
		return nil, err
	}
	status, err := h.live.Persona(chatID, p.TemplateIndex, p.Persona)
	if err != nil {
		return nil, errBadRequest("%v", err)
	}
	return status, nil
}

func (h *Handlers) liveTransport(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		ChatID    int64  `json:"chat_id"`
		Transport string `json:"transport"`
	}
	if err := decodePayload(req, &p); err != nil {
		return nil, err
	}
	chatID, err := chatIDOf(req, p.ChatID)
	if err != nil {
		return nil, err
	}
	status, err := h.live.Transport(chatID, p.Transport)
	if err != nil {
		return nil, errBadRequest("%v", err)
	}
	return status, nil
}

// liveParticipant is the core's participant feed (TDLib
// updateGroupCallParticipant on the assistant session): roster
// + SSRC mapping for speaker detection and context injection.
func (h *Handlers) liveParticipant(_ context.Context, req uds.Request) (any, error) {
	var p struct {
		ChatID        int64  `json:"chat_id"`
		UserID        int64  `json:"user_id"`
		Name          string `json:"name"`
		AudioSourceID int64  `json:"audio_source_id"`
		Action        string `json:"action"`
		IsSpeaking    *bool  `json:"is_speaking"`
	}
	if err := decodePayload(req, &p); err != nil {
		return nil, err
	}
	chatID, err := chatIDOf(req, p.ChatID)
	if err != nil {
		return nil, err
	}
	if p.UserID == 0 {
		return nil, errBadRequest("user_id is required")
	}
	switch p.Action {
	case "joined", "left", "updated":
	default:
		return nil, errBadRequest("unknown participant action %q (want joined|left|updated)", p.Action)
	}
	status := h.live.Participant(chatID, p.Action, livevoice.Participant{
		UserID:        p.UserID,
		Name:          p.Name,
		AudioSourceID: p.AudioSourceID,
	}, p.IsSpeaking)
	return map[string]any{
		"chat_id":      chatID,
		"participants": status.Participants,
		"speaker":      status.Speaker,
	}, nil
}


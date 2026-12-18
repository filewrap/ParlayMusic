package voice

import "fmt"

// Capture side of the ntgcalls binding (unification step 3,
// live voice): inbound participant audio for the Gemini Live
// pipeline. Until now the backend only pushed audio out
// (external microphone source); capture arms the speaker
// external source in playback mode and the frames callback
// (callbacks.go handleVoiceFrames) delivers each inbound frame
// with its SSRC — the rawcall surface Parlay's audio/rawcall.py
// had through py-tgcalls record().
//
// Direction: ntgcalls tags inbound participant audio with
// NTG_STREAM_MODE_PLAYBACK. Our own outgoing frames never
// arrive on the frames callback in playback mode, so loopback
// is dropped by construction (Parlay filtered OUTGOING frames
// explicitly). Device is not filtered: Parlay learned NTgCalls
// tags incoming participant audio as MICROPHONE, not SPEAKER,
// so direction is the only safe filter.

// InboundFrameFunc receives one inbound participant frame:
// 48 kHz stereo s16le PCM (usually 1920 bytes / 10 ms) and the
// SSRC of the participant it came from. It runs on an ntgcalls
// thread and must not block — queue and return.
type InboundFrameFunc func(chatID int64, ssrc int64, pcm []byte)

// OnInboundFrame registers a handler for inbound participant
// frames. Handlers only receive frames for chats whose capture
// was armed with SetCapture.
func (c *Client) OnInboundFrame(fn InboundFrameFunc) {
	c.handlersMu.Lock()
	defer c.handlersMu.Unlock()
	c.inboundFrameHandlers = append(c.inboundFrameHandlers, fn)
}

func (c *Client) copyInboundFrameHandlers() []InboundFrameFunc {
	c.handlersMu.RLock()
	defer c.handlersMu.RUnlock()
	out := make([]InboundFrameFunc, len(c.inboundFrameHandlers))
	copy(out, c.inboundFrameHandlers)
	return out
}

// SetCaptureSource arms inbound capture for chatID: the speaker
// of the playback direction becomes the external source, and
// participant audio starts arriving on the frames callback at
// 48 kHz stereo s16le. There is no disarm call: ntgcalls has no
// documented "remove playback source" shape, and inventing one
// (null speaker) risks undefined library behaviour, so capture
// stays armed for the call's lifetime once armed and the
// consumer drops frames when no live session is engaged. The
// call ending (Stop) tears it down with everything else.
func (c *Client) SetCaptureSource(chatID int64) error {
	return c.SetStreamSources(chatID, StreamModePlayback, MediaDescription{
		Speaker: &AudioDescription{
			MediaSource:  MediaSourceExternal,
			SampleRate:   48000,
			ChannelCount: 2,
			KeepOpen:     false,
		},
	})
}

// OnInboundFrame registers the Manager-level inbound frame
// handler (live voice capture). It is invoked on the ntgcalls
// callback thread: queue and return, never block.
func (m *Manager) OnInboundFrame(fn InboundFrameFunc) {
	m.client.OnInboundFrame(fn)
}

// SetCapture arms inbound capture for a connected call. enabled
// false is a documented no-op (see Client.SetCaptureSource:
// capture stays armed until the call stops; frames are dropped
// consumer-side when no live session is engaged).
func (m *Manager) SetCapture(chatID int64, enabled bool) error {
	if !enabled {
		return nil
	}
	call, ok := m.Get(chatID)
	if !ok || call.State != StateConnected {
		state := "no call"
		if ok {
			state = call.State.String()
		}
		return fmt.Errorf("voice: capture chat %d: no connected call (state %s); call Join first", chatID, state)
	}
	if err := m.client.SetCaptureSource(chatID); err != nil {
		return fmt.Errorf("voice: capture chat %d: set speaker external source: %w", chatID, err)
	}
	return nil
}

// SendFrame pushes one raw 48 kHz stereo frame to the call's
// external source (live-voice playout pump). The music DSP feed
// uses the same sink through Client.SendFrame; the livevoice
// arbiter guarantees only one producer pushes at a time.
func (m *Manager) SendFrame(chatID int64, frame []byte) error {
	if _, err := m.requireCall(chatID, "send frame"); err != nil {
		return err
	}
	return m.client.SendFrame(chatID, frame)
}

// SetMusicBindHook installs the hook run synchronously before a
// music stream binds in a chat (startStream, so every music
// path — play, skip, advance, radio — passes it). Live voice
// uses it as the arbiter preempt: music taking the output
// pauses the AI producer first. The hook must be fast and must
// not call back into startStream.
func (m *Manager) SetMusicBindHook(fn func(chatID int64)) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.musicBindHook = fn
}

func (m *Manager) runMusicBindHook(chatID int64) {
	m.handlersMu.RLock()
	fn := m.musicBindHook
	m.handlersMu.RUnlock()
	if fn != nil {
		fn(chatID)
	}
}

// SetCallStopHook installs the hook run when a call is stopped
// through the Manager (any path: vc.stop, radio stop, idle
// leave, session end). Live voice uses it to disengage its
// provider session so it never outlives the call. The hook runs
// outside the manager lock and must not call Stop recursively.
func (m *Manager) SetCallStopHook(fn func(chatID int64)) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.callStopHook = fn
}

func (m *Manager) runCallStopHook(chatID int64) {
	m.handlersMu.RLock()
	fn := m.callStopHook
	m.handlersMu.RUnlock()
	if fn != nil {
		fn(chatID)
	}
}

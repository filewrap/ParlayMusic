package voice

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"parlay/backend-go/internal/dsp"
)

// JoinFunc completes the voice join handshake for one chat. It
// receives the local connection parameters produced by CreateCall —
// ntgcalls' JSON params object (ufrag, pwd, fingerprints, ssrc),
// called local_sdp in contracts/uds-protocol.md §6 — and must return
// the remote parameters (the transport JSON from the TDLib
// joinVideoChat) and the Telegram group call id. The voice package
// never calls TDLib itself and never touches the UDS socket: Wave 2
// wires this function to the UDS server's JoinRequest
// (contracts/uds-protocol.md §6), which asks the core to run
// joinVideoChat(local_sdp) on the assistant session and returns
// {remote_sdp, group_call_id}.
type JoinFunc func(ctx context.Context, chatID int64, localSDP string) (remoteSDP string, groupCallID int64, err error)

// LeaveFunc leaves the Telegram group call for one chat: the core
// runs TDLib leaveGroupCall on the assistant session. Stopping
// ntgcalls alone does NOT remove the assistant participant —
// without this, /end silences audio but the assistant stays in VC.
type LeaveFunc func(ctx context.Context, chatID int64, groupCallID int64) error

// JoinAssistantFunc is JoinFunc routed to one named assistant
// session in the core pool ("assistant", "assistant-2", ...).
// When set it takes precedence over JoinFunc: rotation is then a
// real session switch, not a label (TODO1-B, TgMusicBot
// calls/playback.go tried-set + nextUntried).
type JoinAssistantFunc func(ctx context.Context, chatID int64, assistantID, localSDP string, video bool) (remoteSDP string, groupCallID int64, err error)

// LeaveAssistantFunc is LeaveFunc routed to the assistant that
// joined the call.
type LeaveAssistantFunc func(ctx context.Context, chatID int64, assistantID string, groupCallID int64) error

// CallState is the lifecycle state of one chat's call.
type CallState int

const (
	// StateCreated means CreateCall succeeded and the handshake has
	// not finished yet.
	StateCreated CallState = iota
	// StateJoining means the JoinFunc is running.
	StateJoining
	// StateConnected means Connect succeeded; the call is live.
	StateConnected
	// StateFailed means a stage failed; FailedStage and FailedReason
	// name it exactly.
	StateFailed
)

// String renders the state for logs and diagnostics.
func (s CallState) String() string {
	switch s {
	case StateCreated:
		return "created"
	case StateJoining:
		return "joining"
	case StateConnected:
		return "connected"
	case StateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// Call is the per-chat call record owned by the Manager.
type Call struct {
	ChatID      int64
	GroupCallID int64
	State       CallState
	Paused      bool
	Muted       bool
	LocalSDP    string
	RemoteSDP   string
	// FailedStage is the join stage that failed ("create_call",
	// "join", or "connect"); empty unless State is StateFailed.
	FailedStage string
	// FailedReason is the exact error from the failed stage.
	FailedReason string
	// FeedEnded is set when the current track's decode stream ends
	// (clean EOF) or the feed dies; FeedErr holds the feed error, or
	// nil on a clean end of stream.
	FeedEnded bool
	FeedErr   error
	// AssistantID is the pool assistant that joined this call.
	AssistantID string
	// VideoJoined: this call was joined with video enabled
	// (is_my_video_enabled). A video track in an audio-only
	// call rejoins instead of playing audio-only.
	VideoJoined bool

	feed *dspFeed
}

// ErrNoFeed is returned by ApplyFX and LoadNext when the chat has
// no live feed: there is no DSP stream to push parameters or a
// next slot into. Callers that record FX for the next track
// (fx.apply with nothing playing) treat this as "recorded, not
// live" rather than as a failure.
var ErrNoFeed = errors.New("voice: no live feed in this chat")

// Manager owns one ntgcalls Client and the per-chat call records.
// It performs the join handshake through its JoinFunc and drives
// the DSP frame feed for playback. It never calls TDLib and
// never touches the UDS socket.
//
// Assistant pool (TODO1-B): up to MaxAssistants named sessions
// ("assistant" primary + "assistant-2".."assistant-10" from
// TD_ASSISTANT_SESSION_DIRS in the core). Per-chat assignment is
// sticky, Join walks a tried-set on Rotate errors, evictions
// expire (EvictTTL / flood-derived), and JoinAssistantFunc
// carries the assistant id over UDS so the core runs
// joinVideoChat on that session. Without JoinAssistantFunc the
// legacy JoinFunc path still works with the single assistant.
type Manager struct {
	client         *Client
	join           JoinFunc
	joinAssistant  JoinAssistantFunc
	createCall     func(chatID int64) (string, error) // test seam
	leave          LeaveFunc
	leaveAssistant LeaveAssistantFunc
	now            func() time.Time

	// dspEngine is the parlay-dsp engine the feeds decode with,
	// installed by SetDSP (main.go, from dsp.New()). A nil engine
	// means Play/PlayStream fail honestly with dsp.ErrUnavailable
	// instead of playing.
	dspEngine dsp.Engine

	mu    sync.Mutex
	calls map[int64]*Call

	// assistants is the rotation registry (item 13). assistantMu
	// guards it separately from mu so an eviction never blocks
	// on a join in progress.
	assistantMu sync.Mutex
	assistants  []Assistant
	assignments map[int64]string

	// joining tracks chats with a Join call in flight, guarded
	// by joiningMu. Join is retried in a loop now (up to
	// MaxAttempts with sleeps between attempts), so the
	// prologue check and the first record creation are no
	// longer one lock hold — without this mark, two concurrent
	// Joins (vc.play under the chat lock, radio's voiceHandoff
	// outside it) could both pass the prologue and run two
	// handshakes for one chat. The mark is the "already in
	// progress" answer; the Connected check still runs first,
	// so a join that just succeeded answers with its group
	// call id instead of "in progress".
	joiningMu sync.Mutex
	joining   map[int64]*joinCall

	// videoMu guards joinVideo (pending join-video intent) and
	// camera (pending camera file per chat) — video.go.
	videoMu   sync.Mutex
	joinVideo map[int64]bool
	camera    map[int64]cameraSpec

	// preJoinHook, when set, runs before CreateCall on every
	// Join (after the already-connected / already-in-progress
	// checks, before any encoder is created). The backend
	// installs the effective-Opus-config applier here
	// (internal/quality, wired by main.go): store override for
	// the joining chat > parlay.toml [quality] explicit keys >
	// voice_profile preset > built-in default. The hook must
	// run before CreateCall because the encoder reads the
	// process-global settings at creation — a hook that ran
	// after Connect would apply to the NEXT call, not this
	// one. A hook error fails the join at stage "opus_config"
	// (the call record lands in StateFailed like any other
	// stage failure, so a retry re-runs the hook).
	preJoinHook func(ctx context.Context, chatID int64) error

	handlersMu               sync.RWMutex
	streamEndHandlers        []StreamEndFunc
	connectionChangeHandlers []ConnectionChangeFunc
	feedEndHandlers          []func(chatID int64, err error)
	transitionHandlers       []func(chatID int64, trackID string)
	// musicBindHook runs before a music stream binds (live
	// voice arbiter preempt; see capture.go SetMusicBindHook).
	musicBindHook func(chatID int64)
	// callStopHook runs when a call record is stopped (live
	// voice disengages so its session never outlives the call).
	callStopHook func(chatID int64)
}

// Assistant is one assistant account in the rotation registry
// (queue-port Tier 2, item 13). ID is the stable name the core
// will one day route a join to; Evicted means a Rotate-class
// error named this account and it is out of rotation until the
// backend restarts. EvictReason is the error that evicted it.
type Assistant struct {
	ID           string
	Evicted      bool
	EvictReason  string
	EvictedUntil time.Time
	LastUsed     time.Time
	Joins        int64
}

// singleAssistantID is the id of the one assistant Parlay has
// today: the core's single shared assistant session. It is the
// registry's only entry until the core-side multi-assistant
// plumbing lands (see the Manager doc).
const singleAssistantID = "assistant"

// NewManager builds a Manager around client. join may be nil only
// when Join will never be called; Join with a nil JoinFunc fails with
// an explicit error instead of pretending to join.
func NewManager(client *Client, join JoinFunc) *Manager {
	m := &Manager{
		client:      client,
		join:        join,
		calls:       make(map[int64]*Call),
		assistants:  []Assistant{{ID: singleAssistantID}},
		assignments: map[int64]string{},
		joining:     map[int64]*joinCall{},
		now:         time.Now,
	}
	// ntgcalls callbacks arrive on library threads and must not
	// block, so the Manager's own dispatch runs in a goroutine.
	if client == nil {
		return m
	}
	client.OnStreamEnd(func(chatID int64, streamType StreamType, device StreamDevice) {
		go m.dispatchStreamEnd(chatID, streamType, device)
	})
	client.OnConnectionChange(func(chatID int64, state ConnectionState, kind ConnectionKind) {
		go m.dispatchConnectionChange(chatID, state, kind)
	})
	return m
}

// SetLeaveFunc wires the TDLib leaveGroupCall half (main.go, via
// the UDS LeaveRequest). Without it Stop can only tear down
// ntgcalls and the assistant participant stays in the call.
func (m *Manager) SetLeaveFunc(f LeaveFunc) { m.leave = f }

// SetJoinAssistantFunc wires pool-routed joins (main.go via UDS).
func (m *Manager) SetJoinAssistantFunc(f JoinAssistantFunc) { m.joinAssistant = f }

// SetLeaveAssistantFunc wires pool-routed leaves (main.go via UDS).
func (m *Manager) SetLeaveAssistantFunc(f LeaveAssistantFunc) { m.leaveAssistant = f }

// SetPreJoinHook installs fn, run before CreateCall on every
// Join (see the preJoinHook field). A nil fn clears the hook.
// It is called once at startup (main.go); calling it while
// joins are running races the next Join, like any other
// one-time wiring call.
func (m *Manager) SetPreJoinHook(fn func(ctx context.Context, chatID int64) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.preJoinHook = fn
}

// OnStreamEnd registers a handler for ntgcalls stream-end events.
func (m *Manager) OnStreamEnd(fn StreamEndFunc) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.streamEndHandlers = append(m.streamEndHandlers, fn)
}

// OnConnectionChange registers a handler for connection changes.
func (m *Manager) OnConnectionChange(fn ConnectionChangeFunc) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.connectionChangeHandlers = append(m.connectionChangeHandlers, fn)
}

// SetDSP installs the parlay-dsp engine the Manager's feeds
// decode with. It is called once at startup (main.go, from
// dsp.New()); calling it while feeds are running is a wiring bug
// and the new engine applies only to feeds started after the call.
func (m *Manager) SetDSP(e dsp.Engine) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dspEngine = e
}

// OnFeedEnd registers a handler invoked when a chat's DSP feed
// ends: err is nil on a clean end of stream (track finished), or the
// exact feed error when the DSP died or the frame pump failed.
func (m *Manager) OnFeedEnd(fn func(chatID int64, err error)) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.feedEndHandlers = append(m.feedEndHandlers, fn)
}

// OnTransition registers a handler invoked when a chat's DSP feed
// promotes its next slot: the track with id trackID is now
// playing, gaplessly, with no rebind. The handler must never
// block the feed pump: handlers dispatch to a worker goroutine
// (see handlers.onTransition). The feed keeps playing the promoted
// slot while the handler runs.
func (m *Manager) OnTransition(fn func(chatID int64, trackID string)) {
	m.handlersMu.Lock()
	defer m.handlersMu.Unlock()
	m.transitionHandlers = append(m.transitionHandlers, fn)
}

// onTransition forwards a DSP slot promotion to the registered
// handlers. It never blocks: it only copies the handler list and
// calls each one, and every handler dispatches asynchronously.
func (m *Manager) onTransition(chatID int64, trackID string) {
	m.handlersMu.RLock()
	handlers := append([]func(chatID int64, trackID string){}, m.transitionHandlers...)
	m.handlersMu.RUnlock()
	for _, fn := range handlers {
		fn(chatID, trackID)
	}
}

func (m *Manager) dispatchStreamEnd(chatID int64, streamType StreamType, device StreamDevice) {
	m.handlersMu.RLock()
	handlers := append([]StreamEndFunc(nil), m.streamEndHandlers...)
	m.handlersMu.RUnlock()
	for _, fn := range handlers {
		fn(chatID, streamType, device)
	}
}

func (m *Manager) dispatchConnectionChange(chatID int64, state ConnectionState, kind ConnectionKind) {
	if state == ConnectionFailed || state == ConnectionTimeout || state == ConnectionClosed {
		m.mu.Lock()
		if call, ok := m.calls[chatID]; ok && call.State == StateConnected {
			call.State = StateFailed
			call.FailedStage = "connection"
			call.FailedReason = fmt.Sprintf("ntgcalls connection %s", stateName(state))
		}
		m.mu.Unlock()
	}
	m.handlersMu.RLock()
	handlers := append([]ConnectionChangeFunc(nil), m.connectionChangeHandlers...)
	m.handlersMu.RUnlock()
	for _, fn := range handlers {
		fn(chatID, state, kind)
	}
}

func stateName(s ConnectionState) string {
	switch s {
	case ConnectionConnected:
		return "connected"
	case ConnectionFailed:
		return "failed"
	case ConnectionTimeout:
		return "timeout"
	case ConnectionClosed:
		return "closed"
	default:
		return "connecting"
	}
}

// Join performs the voice join handshake for chatID and returns the
// group call id:
//
//  1. create_call — the local connection parameters are generated
//     in-process (ntgcalls' JSON params object, not SDP text).
//  2. join — the JoinFunc runs joinVideoChat(local_sdp) via the core
//     and returns the remote parameters plus the group call id.
//  3. connect — the remote parameters complete the handshake in
//     ntgcalls.
//
// A failure at any stage returns an error naming the exact stage and
// reason, leaves the call record in StateFailed with FailedStage /
// FailedReason set, and never reports success. Joining a chat that is
// already connected returns the existing group call id without
// re-running the handshake.
//
// Retry/rotate policy (queue-port Tier 2, items 13 + 16): one
// handshake is attempted at most MaxAttempts times, classified by
// the shared classifier (errors.go). A Fatal or Unknown error
// returns immediately; a Retryable error sleeps RetryDelay
// (ctx-aware — a cancelled context ends the join with the last
// stage error, not a context error) and retries the same
// assistant; a Rotate error evicts the current assistant and
// tries the next healthy one, and when none is healthy the join
// fails with "no healthy assistant available". The per-attempt
// work lives in joinOnce; the policy lives here, so the stages
// never learn about rotation.
func (m *Manager) Join(ctx context.Context, chatID int64) (int64, error) {
	m.mu.Lock()
	if call, ok := m.calls[chatID]; ok && call.State == StateConnected {
		groupCallID := call.GroupCallID
		m.mu.Unlock()
		return groupCallID, nil
	}
	m.mu.Unlock()

	// Join coalescing (deep-audit V1): a second concurrent Join
	// for the same chat waits for the first handshake and shares
	// its result instead of erroring "already in progress" --
	// vc.play under the chat lock and radio/livevoice outside it
	// legitimately race here.
	m.joiningMu.Lock()
	if jc, ok := m.joining[chatID]; ok {
		m.joiningMu.Unlock()
		select {
		case <-jc.done:
			return jc.groupCallID, jc.err
		case <-ctx.Done():
			return 0, fmt.Errorf("voice: join chat %d: %w", chatID, ctx.Err())
		}
	}
	jc := &joinCall{done: make(chan struct{})}
	m.joining[chatID] = jc
	m.joiningMu.Unlock()
	defer func() {
		m.joiningMu.Lock()
		delete(m.joining, chatID)
		m.joiningMu.Unlock()
		close(jc.done)
	}()
	finish := func(id int64, err error) (int64, error) {
		jc.groupCallID, jc.err = id, err
		return id, err
	}

	// Tried-set failover (TgMusicBot playback.go): Rotate errors
	// evict that assistant (TTL) and try the next untried one,
	// across the whole pool; Retryable errors retry the same
	// assistant within MaxAttempts; Fatal/Unknown return at once.
	tried := map[string]bool{}
	retryable := 0
	var lastErr error
	for {
		assistantID := m.pickAssistant(chatID, tried)
		if assistantID == "" {
			if lastErr != nil {
				return finish(0, fmt.Errorf("voice: join chat %d: no healthy assistant available: %w", chatID, lastErr))
			}
			return finish(0, fmt.Errorf("voice: join chat %d: no healthy assistant available", chatID))
		}
		groupCallID, err := m.joinOnce(ctx, chatID, assistantID)
		if err == nil {
			m.noteAssistantUsed(assistantID)
			return finish(groupCallID, nil)
		}
		lastErr = err
		switch Classify(err) {
		case ClassFatal, ClassUnknown:
			return finish(0, err)
		case ClassRotate:
			tried[assistantID] = true
			m.EvictAssistant(assistantID, err.Error(), evictTTLFor(err))
			log.Printf("voice: join chat %d: assistant %q rotate-evicted (%v); trying next untried", chatID, assistantID, err)
		case ClassRetryable:
			retryable++
			if retryable >= MaxAttempts {
				return finish(0, fmt.Errorf("voice: join chat %d: failed after %d attempts: %w", chatID, MaxAttempts, lastErr))
			}
			delay := RetryDelay(err)
			log.Printf("voice: join chat %d: attempt failed (%v); retrying same assistant %q in %s", chatID, err, assistantID, delay)
			if !sleepCtx(ctx, delay) {
				return finish(0, lastErr)
			}
		}
	}
}

// sleepCtx sleeps d, or returns false early when ctx is done. A
// zero or negative d returns true at once.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// joinOnce runs one join handshake for chatID: the pre-join hook,
// CreateCall, the JoinFunc, and Connect. It creates a fresh call
// record (a previous attempt left StateFailed, which Join's
// prologue lets through) and leaves it StateFailed with
// FailedStage / FailedReason on any stage failure. Callers must
// have run Join's prologue (already-connected / already-in-progress
// checks) — joinOnce does not repeat them.
func (m *Manager) joinOnce(ctx context.Context, chatID int64, assistantID string) (int64, error) {
	m.mu.Lock()
	call := &Call{ChatID: chatID, State: StateCreated, AssistantID: assistantID}
	m.calls[chatID] = call
	hook := m.preJoinHook
	m.mu.Unlock()

	fail := func(stage string, err error) (int64, error) {
		// Best-effort teardown of the half-created call; the
		// teardown error never masks the stage error.
		_ = m.client.Stop(chatID)
		m.mu.Lock()
		call.State = StateFailed
		call.FailedStage = stage
		call.FailedReason = err.Error()
		m.mu.Unlock()
		return 0, fmt.Errorf("voice: join chat %d: %s: %w", chatID, stage, err)
	}

	log.Printf("voice: initiating join for chat %d", chatID)
	// The pre-join hook applies the effective Opus config for
	// this chat before any encoder is created (see the
	// preJoinHook field): a hook error fails the join at stage
	// "opus_config" instead of joining with unknown encoder
	// settings.
	if hook != nil {
		if err := hook(ctx, chatID); err != nil {
			return fail("opus_config", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail("create_call", fmt.Errorf("context done before create_call: %w", err))
	}
	createCall := m.createCall
	if createCall == nil {
		createCall = m.client.CreateCall
	}
	localSDP, err := createCall(chatID)
	if err != nil {
		return fail("create_call", err)
	}
	log.Printf("voice: CreateCall succeeded for chat %d (local_sdp len: %d)", chatID, len(localSDP))
	m.mu.Lock()
	call.LocalSDP = localSDP
	call.State = StateJoining
	m.mu.Unlock()

	if m.join == nil && m.joinAssistant == nil {
		return fail("join", errors.New("no JoinFunc configured: the voice package never calls TDLib itself; Wave 2 must wire Join to the UDS JoinRequest"))
	}
	log.Printf("voice: invoking JoinFunc for chat %d via assistant %q", chatID, assistantID)
	var remoteSDP string
	var groupCallID int64
	if m.joinAssistant != nil {
		remoteSDP, groupCallID, err = m.joinAssistant(ctx, chatID, assistantID, localSDP, m.JoinVideoWanted(chatID))
	} else {
		remoteSDP, groupCallID, err = m.join(ctx, chatID, localSDP)
	}
	if err != nil {
		log.Printf("voice: JoinFunc returned error for chat %d: %v", chatID, err)
		return fail("join", err)
	}
	if remoteSDP == "" {
		log.Printf("voice: JoinFunc returned empty remote SDP for chat %d", chatID)
		return fail("join", errors.New("JoinFunc returned an empty remote SDP"))
	}
	log.Printf("voice: JoinFunc succeeded for chat %d (remote_sdp len: %d, group_call_id: %d), connecting ntgcalls...", chatID, len(remoteSDP), groupCallID)
	if err := ctx.Err(); err != nil {
		return fail("connect", fmt.Errorf("context done before connect: %w", err))
	}
	// Connect is bounded by ctx and by the client's connect
	// timeout (timeouts.join_ms): a Connect wedged inside the
	// library returns by the deadline instead of holding the
	// join handler — and the per-chat lock — past it, and the
	// call record lands in StateFailed so the next voice-state
	// action (and a retry) is not starved behind the dead join.
	if err := m.client.Connect(ctx, chatID, remoteSDP); err != nil {
		log.Printf("voice: ntgcalls Connect failed for chat %d: %v", chatID, err)
		return fail("connect", err)
	}
	log.Printf("voice: ntgcalls Connect succeeded for chat %d (group_call_id %d)", chatID, groupCallID)
	m.mu.Lock()
	call.RemoteSDP = remoteSDP
	call.GroupCallID = groupCallID
	call.State = StateConnected
	call.VideoJoined = m.JoinVideoWanted(chatID)
	m.mu.Unlock()
	return groupCallID, nil
}

// Play starts playback of the resolved stream source (URL or local
// file path) in chatID's live call. It binds the external audio source
// and starts the room's persistent DSP feed; on a track change the
// previous feed is stopped and a new one started — the feed is
// restarted only on track change, never per call or per frame. Play
// requires a connected call; it does not join. opts carries the
// room's DSP parameters (speed, bass, volume, FX preset) and is
// applied to the stream from its first frame.
//
// The source is opened in Go — http(s) URLs with an HTTP GET, local
// paths with os.Open — and the body is handed to the DSP as its
// byte source. There is no ffmpeg anywhere in this path. Note the
// one behaviour the old ffmpeg feed had that Go does not: ffmpeg
// reconnected a dropped HTTP stream; a mid-stream read failure
// now ends the track (the feed error advances the room), it does
// not silently reconnect.
func (m *Manager) Play(ctx context.Context, chatID int64, source string, opts dsp.Options) error {
	return m.PlayAt(ctx, chatID, source, opts, 0)
}

// PlayAt is Play starting at startSec seconds into the track —
// the seek path. The source is always opened from byte 0 so the
// container header/moov is intact for probe; the DSP seeks to
// startSec inside the complete file. (The old Range byte-offset
// feed handed the probe a headerless MP4 slice: "probe failed:
// end of stream", and the killed old feed made the song repeat
// from the start — 2026-12-12.)
func (m *Manager) PlayAt(ctx context.Context, chatID int64, source string, opts dsp.Options, startSec int64) error {
	if strings.TrimSpace(source) == "" {
		return fmt.Errorf("voice: play chat %d: empty audio source", chatID)
	}
	if startSec > 0 {
		opts.StartSec = float64(startSec)
	}
	r, err := openSourceAt(ctx, source, 0)
	if err != nil {
		return fmt.Errorf("voice: play chat %d: %w", chatID, err)
	}
	if err := m.startStream(ctx, chatID, r, opts); err != nil {
		_ = r.Close()
		return err
	}
	return nil
}

// openSource opens source for DSP decoding: an http(s) URL is
// fetched (the body streams; a non-2xx status is an error), any
// other path is opened as a local file.
//
// A YouTube signed URL 403s for a few seconds after it is issued —
// the videoplayback edge's signature check lags the player API's
// response. The play path opens the URL 2-4s after resolve (the join
// handshake runs first), so the first attempt can still land inside
// the window. A 403 is therefore retried with a 2s backoff (up to
// 4 retries, ~8s worst case; the URL is valid for hours) before
// surfacing as an error.
//
// The returned body is validated before the DSP ever sees it
// (queue-port Tier 2, item 15 — the streaming twin of the
// prefetch prefix check): an empty body, or a body whose first
// byte is `{`, `<`, or `[`, is a JSON/HTML error document
// masquerading as media, not audio, and fails here instead of
// feeding the decoder garbage that ends the track silently.
// No real media format starts with those bytes (MP3 "ID3"/0xFF,
// FLAC "fLaC", OGG "OggS", WebM 0x1A, MP4 box size + "ftyp",
// WAV "RIFF").
// Persistent audio cache: spooled files survive in the data dir
// keyed by CDN host+path (signature query ignored). Repeat play
// opens the cached file directly — no refetch (2026-12-12).
func audioCacheDir() string {
	if d := os.Getenv("PARLAY_AUDIO_CACHE_DIR"); d != "" {
		return d
	}
	if _, err := os.Stat("/data"); err == nil {
		return "/data/audio-cache"
	}
	return filepath.Join(os.TempDir(), "parlay-audio-cache")
}

func audioCachePath(source string) string {
	u, err := url.Parse(source)
	if err != nil || u.Host == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(audioCacheKeyMaterial(u)))
	return filepath.Join(audioCacheDir(), hex.EncodeToString(sum[:16]))
}

func persistAudioCache(source, spoolPath string) {
	dst := audioCachePath(source)
	if dst == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return
	}
	if _, err := os.Stat(dst); err == nil {
		return
	}
	in, err := os.Open(spoolPath)
	if err != nil {
		return
	}
	defer in.Close()
	// Unique tmp per persist: concurrent persists of one key
	// used to race on the shared dst.tmp (C4).
	out, err := os.CreateTemp(filepath.Dir(dst), ".persist-*.tmp")
	if err != nil {
		return
	}
	tmp := out.Name()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if !audioCacheValid(tmp) {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, dst); err == nil {
		pruneAudioCache(false)
		if st, serr := os.Stat(dst); serr == nil {
			log.Printf("cache store: audio %s %d bytes", streamURLShort(source), st.Size())
		}
	}
}

// openHLS streams an HLS playlist: variant selection, then
// segments concatenated in order (live playlists re-polled).
type hlsReader struct {
	base   string
	segs   []string
	seen   map[string]bool
	cur    io.ReadCloser
	live   bool
	closed bool
}

func fetchPlaylist(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("hls playlist HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(b), err
}

func parseHLS(body, base string) (variant string, segs []string, live bool) {
	live = !strings.Contains(body, "#EXT-X-ENDLIST")
	lines := strings.Split(body, "\n")
	for i, ln := range lines {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "#EXT-X-STREAM-INF") && i+1 < len(lines) {
			variant = resolveHLSURL(base, strings.TrimSpace(lines[i+1]))
		}
		if ln != "" && !strings.HasPrefix(ln, "#") {
			segs = append(segs, resolveHLSURL(base, ln))
		}
	}
	return variant, segs, live
}

func resolveHLSURL(base, ref string) string {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	u, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return u.ResolveReference(r).String()
}

func openHLS(ctx context.Context, source string) (io.ReadCloser, error) {
	body, err := fetchPlaylist(ctx, source)
	if err != nil {
		return nil, err
	}
	variant, segs, live := parseHLS(body, source)
	if variant != "" {
		body, err = fetchPlaylist(ctx, variant)
		if err != nil {
			return nil, err
		}
		_, segs, live = parseHLS(body, variant)
		source = variant
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("hls: no segments in %s", streamURLShort(source))
	}
	log.Printf("voice: hls %s %d segments live=%v", streamURLShort(source), len(segs), live)
	return &hlsReader{base: source, segs: segs, seen: map[string]bool{}, live: live}, nil
}

func (h *hlsReader) Read(p []byte) (int, error) {
	for {
		if h.closed {
			return 0, io.ErrClosedPipe
		}
		if h.cur == nil {
			if len(h.segs) == 0 {
				if !h.live {
					return 0, io.EOF
				}
				time.Sleep(2 * time.Second)
				body, err := fetchPlaylist(context.Background(), h.base)
				if err != nil {
					return 0, err
				}
				_, segs, live := parseHLS(body, h.base)
				h.live = live
				for _, s := range segs {
					if !h.seen[s] {
						h.segs = append(h.segs, s)
					}
				}
				continue
			}
			seg := h.segs[0]
			h.segs = h.segs[1:]
			h.seen[seg] = true
			resp, err := http.Get(seg)
			if err != nil {
				continue
			}
			if resp.StatusCode != 200 {
				_ = resp.Body.Close()
				continue
			}
			h.cur = resp.Body
		}
		n, err := h.cur.Read(p)
		if err == io.EOF {
			_ = h.cur.Close()
			h.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (h *hlsReader) Close() error {
	h.closed = true
	if h.cur != nil {
		return h.cur.Close()
	}
	return nil
}

// WarmAudioCache downloads a stream URL into the persistent audio
// cache in background (autoplay prefetch while current plays).
func WarmAudioCache(source string) {
	cp := audioCachePath(source)
	if cp != "" && audioCacheValid(cp) {
		return
	}
	if cp != "" && !claimWarm(cp) {
		return // duplicate warm already in flight
	}
	go func() {
		if cp != "" {
			defer releaseWarm(cp)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			return
		}
		defer resp.Body.Close()
		tmp, err := os.CreateTemp("", "parlay-warm-*")
		if err != nil {
			return
		}
		defer os.Remove(tmp.Name())
		if _, err := io.Copy(tmp, resp.Body); err != nil {
			_ = tmp.Close()
			return
		}
		_ = tmp.Close()
		persistAudioCache(source, tmp.Name())
		log.Printf("cache warm: %s prefetched", streamURLShort(source))
	}()
}

func openSource(ctx context.Context, source string) (io.ReadCloser, error) {
	return openSourceAt(ctx, source, 0)
}

func openSourceAt(ctx context.Context, source string, offsetBytes int64) (io.ReadCloser, error) {
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		if strings.Contains(strings.ToLower(source), ".m3u8") {
			hls, herr := openHLS(ctx, source)
			if herr != nil {
				return nil, herr
			}
			return validateMediaStream(ctx, hls, source, nil)
		}
		if cp := audioCachePath(source); cp != "" {
			if st, err := os.Stat(cp); err == nil && st.Size() > 0 {
				if !audioCacheValid(cp) {
					_ = os.Remove(cp) // corrupt entry: refetch
				} else if f, ferr := os.Open(cp); ferr == nil {
					log.Printf("cache hit: audio %s %d bytes, no refetch", streamURLShort(source), st.Size())
					return validateMediaStream(ctx, f, source, nil)
				}
			}
		}
		// The body must outlive the vc.play request deadline: playback
		// streams for minutes after the handler returns. Detach from
		// the request context (own 10m cap); the returned reader's
		// Close cancels it.
		spoolCtx, spoolCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		var resp *http.Response
		for attempt := 0; ; attempt++ {
			req, err := http.NewRequestWithContext(spoolCtx, http.MethodGet, source, nil)
			if err != nil {
				spoolCancel()
				return nil, fmt.Errorf("open stream URL: %w", err)
			}
			if offsetBytes > 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offsetBytes))
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
			if u, perr := url.Parse(source); perr == nil && (strings.HasSuffix(u.Hostname(), "music.126.net") || strings.HasSuffix(u.Hostname(), "music.163.com")) {
				req.Header.Set("Referer", "https://music.163.com/")
			}
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				spoolCancel()
				return nil, fmt.Errorf("open stream URL: %w", err)
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return validateMediaStream(ctx, resp.Body, source, spoolCancel)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || attempt >= 4 {
				log.Printf("voice: open stream URL: HTTP %d (%s)", resp.StatusCode, streamURLShort(source))
				spoolCancel()
				return nil, fmt.Errorf("open stream URL: HTTP %d", resp.StatusCode)
			}
			log.Printf("voice: open stream URL: HTTP 403 on fresh signed URL, retry %d/4 in 2s", attempt+1)
			select {
			case <-ctx.Done():
				spoolCancel()
				return nil, fmt.Errorf("open stream URL: %w", ctx.Err())
			case <-time.After(2 * time.Second):
			}
		}
	}
	f, err := os.Open(source)
	if err != nil {
		return nil, fmt.Errorf("open audio file: %w", err)
	}
	return validateMediaStream(ctx, f, source, nil)
}

// validateMediaStream peeks the first byte of r and rejects an
// empty body or a body that opens with `{`, `<`, or `[` — a
// JSON/HTML error document, not media (item 15). The peeked byte
// is replayed: the returned reader yields the whole stream from
// the start, so the DSP reads exactly what it would have read.
// The caller owns the returned ReadCloser; on error r is closed.
func validateMediaStream(ctx context.Context, r io.ReadCloser, source string, cancel context.CancelFunc) (io.ReadCloser, error) {
	display := source
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		display = streamURLShort(source)
	}
	// The DSP probe requires a seekable MediaSource. Preserve that
	// capability for local files instead of hiding it behind a plain
	// bufio.Reader.
	if seeker, ok := r.(io.ReadSeeker); ok {
		if cancel != nil {
			defer cancel()
		}
		var first [1]byte
		if _, err := seeker.Read(first[:]); err != nil {
			_ = r.Close()
			if err == io.EOF {
				return nil, fmt.Errorf("open stream: empty response (0 bytes) for %s", display)
			}
			return nil, fmt.Errorf("open stream: peek first byte: %w", err)
		}
		if err := validateMediaFirstByte(first[0], display); err != nil {
			_ = r.Close()
			return nil, err
		}
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			_ = r.Close()
			return nil, fmt.Errorf("open stream: rewind: %w", err)
		}
		return struct {
			io.ReadSeeker
			io.Closer
		}{seeker, r}, nil
	}

	// HTTP bodies are forward-only. Spool progressively to a temp
	// file: a background goroutine downloads while the DSP reads
	// what has landed. Playback starts after an initial buffer
	// instead of after the whole track — a 66MB hires NetEase file
	// spooling whole blew the 30s vc.play deadline (2026-12-11).
	// Seek within downloaded bytes is instant; seek past them (MP4
	// moov probe) waits for the download to reach there.
	br := bufio.NewReader(r)
	head, _ := br.Peek(12)
	isMP4 := len(head) >= 8 && string(head[4:8]) == "ftyp"
	b, err := br.Peek(1)
	if err != nil {
		_ = r.Close()
		if cancel != nil {
			cancel()
		}
		if err == io.EOF {
			return nil, fmt.Errorf("open stream: empty response (0 bytes) for %s", display)
		}
		return nil, fmt.Errorf("open stream: peek first byte: %w", err)
	}
	if err := validateMediaFirstByte(b[0], display); err != nil {
		_ = r.Close()
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	tmp, err := os.CreateTemp("", "parlay-audio-*")
	if err != nil {
		_ = r.Close()
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("open stream: create seekable spool: %w", err)
	}
	pf := &progressiveAudioFile{file: tmp, path: tmp.Name(), body: r, cancel: cancel}
	pf.cond = sync.NewCond(&pf.mu)
	go pf.download(br)
	// Initial buffer: enough for probe + first frames. Detached
	// 120s deadline: the caller's ctx (30s advance budget) killed
	// autoplay binds mid-spool ("spool media: context deadline
	// exceeded", assistant left VC — 2026-12-12).
	spoolCtx, spoolCancel2 := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
	defer spoolCancel2()
	if err := pf.waitDownloaded(spoolCtx, initialSpoolBytes); err != nil {
		_ = pf.Close()
		return nil, fmt.Errorf("open stream: spool media: %w", err)
	}
	if isMP4 {
		// MP4/M4A (JioSaavn _320.mp4): symphonia isomp4 probe
		// seeks for moov, often at EOF; feeding it a still-
		// growing stream fails probe ("stream is not seekable")
		// before first frame (live 2026-12-11). Spool the whole
		// file first — CDN is fast, deadline is 120s — then the
		// DSP feeder pushes from disk and probe seeks freely.
		if err := pf.waitDownloaded(spoolCtx, 1<<62); err != nil {
			_ = pf.Close()
			return nil, fmt.Errorf("open stream: spool mp4: %w", err)
		}
		log.Printf("voice: mp4 spool complete %s %d bytes", display, pf.downloadedBytes())
		go persistAudioCache(source, pf.path)
	}
	log.Printf("voice: progressive spool %s buffered %d bytes, download continues", display, pf.downloadedBytes())
	return pf, nil
}

const initialSpoolBytes = 512 << 10

// progressiveAudioFile is a growing temp file fed by a background
// download. Read blocks at the download frontier until more bytes
// land or the download ends; Close cancels the download and removes
// the file once the writer exits.
type progressiveAudioFile struct {
	file   *os.File
	path   string
	body   io.ReadCloser
	cancel context.CancelFunc

	mu         sync.Mutex
	cond       *sync.Cond
	downloaded int64
	done       bool
	dlErr      error
	pos        int64
	closed     bool
}

func (f *progressiveAudioFile) download(br *bufio.Reader) {
	buf := make([]byte, 64<<10)
	var err error
	for {
		var n int
		n, err = br.Read(buf)
		if n > 0 {
			if _, werr := f.file.Write(buf[:n]); werr != nil {
				err = werr
				break
			}
			f.mu.Lock()
			f.downloaded += int64(n)
			f.cond.Broadcast()
			f.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	_ = f.body.Close()
	f.mu.Lock()
	f.done = true
	if err != io.EOF {
		f.dlErr = err
	}
	closed := f.closed
	f.cond.Broadcast()
	f.mu.Unlock()
	if closed {
		_ = f.file.Close()
		_ = os.Remove(f.path)
	}
}

func (f *progressiveAudioFile) downloadedBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.downloaded
}

// waitDownloaded blocks until at least n bytes landed, the download
// finished, or ctx ends.
func (f *progressiveAudioFile) waitDownloaded(ctx context.Context, n int64) error {
	done := make(chan error, 1)
	go func() {
		f.mu.Lock()
		for f.downloaded < n && !f.done {
			f.cond.Wait()
		}
		err := f.dlErr
		got := f.downloaded
		f.mu.Unlock()
		if got == 0 && err != nil {
			done <- err
			return
		}
		done <- nil
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func (f *progressiveAudioFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	for f.pos >= f.downloaded && !f.done && !f.closed {
		f.cond.Wait()
	}
	if f.closed {
		f.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if f.pos >= f.downloaded {
		err := f.dlErr
		f.mu.Unlock()
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	avail := f.downloaded - f.pos
	if int64(len(p)) > avail {
		p = p[:avail]
	}
	pos := f.pos
	f.mu.Unlock()
	n, err := f.file.ReadAt(p, pos)
	f.mu.Lock()
	f.pos += int64(n)
	f.mu.Unlock()
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}

func (f *progressiveAudioFile) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = f.pos + offset
	case io.SeekEnd:
		for !f.done && !f.closed {
			f.cond.Wait()
		}
		target = f.downloaded + offset
	default:
		return 0, fmt.Errorf("seek: invalid whence %d", whence)
	}
	if target < 0 {
		return 0, fmt.Errorf("seek: negative position %d", target)
	}
	f.pos = target
	return target, nil
}

func (f *progressiveAudioFile) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	done := f.done
	f.cond.Broadcast()
	f.mu.Unlock()
	if f.cancel != nil {
		f.cancel()
	}
	_ = f.body.Close()
	if done {
		_ = f.file.Close()
		_ = os.Remove(f.path)
	}
	// If still downloading, download() removes the file on exit.
	return nil
}

func validateMediaFirstByte(first byte, display string) error {
	switch first {
	case '{', '<', '[':
		return fmt.Errorf("open stream: response for %s starts with %q — an error document, not media", display, string(first))
	default:
		return nil
	}
}

// temporaryAudioFile owns the complete HTTP response and removes it when
// the DSP closes the source.
type temporaryAudioFile struct {
	*os.File
	path string
}

func (f *temporaryAudioFile) Close() error {
	err := f.File.Close()
	if removeErr := os.Remove(f.path); err == nil {
		err = removeErr
	}
	return err
}

// streamURLShort renders a stream URL for logs: host plus the
// itag/ip query params that identify the signed format.
func streamURLShort(source string) string {
	u, err := url.Parse(source)
	if err != nil {
		return source[:min(len(source), 80)]
	}
	return fmt.Sprintf("%s itag=%s ip=%s", u.Host, u.Query().Get("itag"), u.Query().Get("ip"))
}

// PlayStream starts playback of a pre-buffered stream (the
// Phase 4 prefetch handle) in chatID's live call. It is the same
// DSP path as Play, but the decode input is the prefetch reader —
// the opening seconds are already in memory, so the first frames
// need no fresh HTTP open — instead of a URL or file path. Like
// Play it requires a connected call, binds the external audio
// source, and (re)starts the room's persistent feed on track
// change. opts carries the room's DSP parameters and is applied
// from the first frame.
func (m *Manager) PlayStream(ctx context.Context, chatID int64, r io.ReadCloser, opts dsp.Options) error {
	if r == nil {
		return fmt.Errorf("voice: play stream chat %d: nil stream reader", chatID)
	}
	return m.startStream(ctx, chatID, r, opts)
}

// WaitForFrames blocks until the current feed has sent real PCM to
// ntgcalls. A connected call and a started DSP goroutine are not proof of
// audio; this is the explicit audible-playback readiness gate.
func (m *Manager) WaitForFrames(ctx context.Context, chatID int64) error {
	m.mu.Lock()
	call, ok := m.calls[chatID]
	var feed *dspFeed
	if ok {
		feed = call.feed
	}
	m.mu.Unlock()
	if !ok || feed == nil {
		return fmt.Errorf("voice: wait for frames chat %d: no active feed", chatID)
	}
	return feed.WaitForFrames(ctx)
}

// startStream is the shared Play/PlayStream construction: bind the
// external audio source, open the DSP stream for r with opts, and
// start the feed pump. The caller owns r on error (startStream
// closes it when the DSP stream fails to open); on success the
// DSP stream owns it.
//
// Hot-swap (queue-port Tier 2, item 12): this already IS the
// hot-swap — the old feed is stopped and SetExternalAudioSource
// re-binds the source inside the EXISTING live call; the call is
// never left and re-joined for a track change. The only rejoin
// leg is the set_source failure below, which marks the call
// record failed so the session ends and a fresh /play rejoins.
func (m *Manager) startStream(ctx context.Context, chatID int64, r io.ReadCloser, opts dsp.Options) error {
	if err := opts.Validate(); err != nil {
		return fmt.Errorf("voice: play stream chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	call, ok := m.calls[chatID]
	if !ok || call.State != StateConnected {
		state := "no call"
		if ok {
			state = call.State.String()
		}
		m.mu.Unlock()
		return fmt.Errorf("voice: play stream chat %d: no connected call (state %s); call Join first", chatID, state)
	}
	engine := m.dspEngine
	oldFeed := call.feed
	m.mu.Unlock()
	// Prove-then-swap (2026-12-12): the old feed keeps playing
	// until the new stream has produced its first real frame.
	// Stopping the old feed first meant a failed seek/bind killed
	// playback and the advance path restarted the song from the
	// beginning. On any failure below before the swap, the old
	// feed is untouched.
	// Live-voice arbiter preempt: music taking the output
	// pauses the AI producer before this bind pushes frames,
	// so the two producers never interleave into the external
	// source. No-op when no live session is engaged.
	m.runMusicBindHook(chatID)
	if engine == nil {
		return fmt.Errorf("voice: play stream chat %d: %w", chatID, dsp.ErrUnavailable)
	}
	// Camera leg (/vplay): when a camera file is pending for
	// this chat, bind microphone + camera together; otherwise
	// bind microphone only, which also clears any camera left
	// from a previous video track. A camera bind failure fails
	// the stream honestly — never audio-only for a video track.
	var camera *VideoDescription
	if spec, ok := m.cameraFor(chatID); ok {
		camera = cameraDescription(spec)
	}
	if err := m.client.SetExternalAudioAndCameraSource(chatID, camera); err != nil {
		// Hot-swap failure (queue-port Tier 2, item 12): this
		// IS the hot-swap — startStream already swaps the
		// source inside the live call instead of leaving and
		// rejoining, and the old feed was stopped above. When
		// the swap itself fails the call record is dead (the
		// ntgcalls side has no source to feed), so the record
		// is marked failed here, stage "set_source" — the
		// NoxBeats rule (erase the call record on set_source
		// failure and fall through to a full rejoin). Leaving
		// it StateConnected would make every later bind retry
		// the same dead swap and drain the queue track by
		// track; marked failed, hasLiveCall goes false and
		// the advance path ends the session, and a fresh
		// /play rejoins — the rejoin leg of the hot-swap
		// rule. The video-flag rejoin case lives in
		// EnsureVideoCall (video.go), before the bind.
		m.mu.Lock()
		if current, ok := m.calls[chatID]; ok && current == call {
			current.State = StateFailed
			current.FailedStage = "set_source"
			current.FailedReason = err.Error()
		}
		m.mu.Unlock()
		log.Printf("voice: play stream chat %d: set external audio source failed (%v); call marked failed", chatID, err)
		return fmt.Errorf("voice: play stream chat %d: set external audio source: %w", chatID, err)
	}
	stream, err := engine.OpenStream(ctx, r, opts)
	if err != nil {
		return fmt.Errorf("voice: play stream chat %d: open DSP stream: %w", chatID, err)
	}
	// Pre-pull the first frame (bounded): probe/seek failure
	// surfaces here, old feed still playing.
	type frameRes struct {
		frame      []byte
		transition bool
		err        error
	}
	resCh := make(chan frameRes, 1)
	go func() {
		f, tr, ferr := stream.ReadFrame()
		resCh <- frameRes{f, tr, ferr}
	}()
	var first frameRes
	select {
	case first = <-resCh:
	case <-time.After(20 * time.Second):
		_ = stream.Close()
		return fmt.Errorf("voice: play stream chat %d: first frame timeout", chatID)
	}
	if first.err != nil {
		_ = stream.Close()
		return fmt.Errorf("voice: play stream chat %d: first frame: %w", chatID, first.err)
	}
	// New stream proven: now stop the old feed and swap.
	if oldFeed != nil {
		oldFeed.Stop()
	}
	m.mu.Lock()
	if current, ok := m.calls[chatID]; ok && current == call {
		call.FeedEnded = false
		call.FeedErr = nil
	}
	m.mu.Unlock()
	stream = &prefixStream{Stream: stream, frame: first.frame, transition: first.transition}
	feed, err := startDSPFeed(ctx, m.client, chatID, stream, func(feedErr error) {
		m.onFeedEnd(chatID, feedErr)
	}, func(trackID string) {
		m.onTransition(chatID, trackID)
	})
	if err != nil {
		_ = stream.Close()
		return fmt.Errorf("voice: play stream chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	// The call may have been stopped while the feed was starting.
	if current, ok := m.calls[chatID]; ok && current == call && current.State == StateConnected {
		call.feed = feed
	} else {
		m.mu.Unlock()
		feed.Stop()
		return fmt.Errorf("voice: play stream chat %d: call ended while the feed was starting", chatID)
	}
	m.mu.Unlock()
	return nil
}

// ApplyFX applies a live zero-restart parameter change to the
// running DSP stream in chatID. A nil error is the DSP's
// confirmation that the effect is active. ErrNoFeed when the chat
// has no live feed (fx.apply records the preset for the next
// track instead).
func (m *Manager) ApplyFX(chatID int64, opts dsp.Options) error {
	m.mu.Lock()
	call, ok := m.calls[chatID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("voice: apply fx chat %d: %w", chatID, ErrNoFeed)
	}
	feed := call.feed
	m.mu.Unlock()
	if feed == nil {
		return fmt.Errorf("voice: apply fx chat %d: %w", chatID, ErrNoFeed)
	}
	if err := feed.ApplyOptions(opts); err != nil {
		return fmt.Errorf("voice: apply fx chat %d: %w", chatID, err)
	}
	return nil
}

// LoadNext loads the next slot of the running DSP stream in
// chatID: the track that will start gaplessly when the active slot
// ends. r is the next track's byte source (a PrefbufferedStream
// reader), opts its DSP parameters, trackID the id the transition
// fires with. ErrNoFeed when the chat has no live feed.
func (m *Manager) LoadNext(chatID int64, r io.ReadCloser, opts dsp.Options, trackID string) error {
	m.mu.Lock()
	call, ok := m.calls[chatID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("voice: load next chat %d: %w", chatID, ErrNoFeed)
	}
	feed := call.feed
	m.mu.Unlock()
	if feed == nil {
		return fmt.Errorf("voice: load next chat %d: %w", chatID, ErrNoFeed)
	}
	if err := feed.LoadNext(r, opts, trackID); err != nil {
		return fmt.Errorf("voice: load next chat %d: %w", chatID, err)
	}
	return nil
}

// onFeedEnd records the feed outcome and notifies handlers. It never
// stops the feed itself: it runs on the feed pump goroutine, and
// stopping there would deadlock on the pump's exit.
func (m *Manager) onFeedEnd(chatID int64, feedErr error) {
	m.mu.Lock()
	if call, ok := m.calls[chatID]; ok {
		call.FeedEnded = true
		call.FeedErr = feedErr
	}
	m.mu.Unlock()
	m.handlersMu.RLock()
	handlers := append([]func(chatID int64, err error){}, m.feedEndHandlers...)
	m.handlersMu.RUnlock()
	for _, fn := range handlers {
		fn(chatID, feedErr)
	}
}

// Pause pauses playback in chatID. The library-level pause is a
// no-op for the external source (ntgcalls only pauses file/shell
// readers), so the decode feed is gated as well; the returned bool is
// the library's "changed" flag, not the paused state.
func (m *Manager) Pause(chatID int64) (bool, error) {
	call, err := m.requireCall(chatID, "pause")
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	feed := call.feed
	m.mu.Unlock()
	if feed != nil {
		feed.Pause()
	}
	changed, err := m.client.Pause(chatID)
	if err != nil {
		if feed != nil {
			feed.Resume()
		}
		return false, fmt.Errorf("voice: pause chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	call.Paused = true
	m.mu.Unlock()
	return changed, nil
}

// Resume resumes playback in chatID. The returned bool is the
// library's "changed" flag (see Pause).
func (m *Manager) Resume(chatID int64) (bool, error) {
	call, err := m.requireCall(chatID, "resume")
	if err != nil {
		return false, err
	}
	changed, err := m.client.Resume(chatID)
	if err != nil {
		return false, fmt.Errorf("voice: resume chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	feed := call.feed
	call.Paused = false
	m.mu.Unlock()
	if feed != nil {
		feed.Resume()
	}
	return changed, nil
}

// Mute mutes playback in chatID. Unlike pause, the library-level mute
// works for the external source (it toggles the outgoing track), so
// no feed gating is needed. The returned bool is the library's
// "changed" flag.
func (m *Manager) Mute(chatID int64) (bool, error) {
	call, err := m.requireCall(chatID, "mute")
	if err != nil {
		return false, err
	}
	changed, err := m.client.Mute(chatID)
	if err != nil {
		return false, fmt.Errorf("voice: mute chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	call.Muted = true
	m.mu.Unlock()
	return changed, nil
}

// Unmute unmutes playback in chatID. The returned bool is the
// library's "changed" flag (see Mute).
func (m *Manager) Unmute(chatID int64) (bool, error) {
	call, err := m.requireCall(chatID, "unmute")
	if err != nil {
		return false, err
	}
	changed, err := m.client.Unmute(chatID)
	if err != nil {
		return false, fmt.Errorf("voice: unmute chat %d: %w", chatID, err)
	}
	m.mu.Lock()
	call.Muted = false
	m.mu.Unlock()
	return changed, nil
}

// Stop ends the call in chatID: the decode feed is stopped first,
// then the ntgcalls call, and the record is removed. The record is
// removed even when the ntgcalls stop fails, because a failed stop
// means the library side is already gone.
func (m *Manager) Stop(chatID int64) error {
	m.mu.Lock()
	call, ok := m.calls[chatID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("voice: stop chat %d: no active call", chatID)
	}
	feed := call.feed
	call.feed = nil
	groupCallID := call.GroupCallID
	assistantID := call.AssistantID
	delete(m.calls, chatID)
	m.mu.Unlock()
	m.runCallStopHook(chatID)
	m.SetCameraFile(chatID, "", 0)
	m.SetJoinVideoWanted(chatID, false)
	if feed != nil {
		feed.Stop()
	}
	var stopErr error
	if err := m.client.Stop(chatID); err != nil {
		stopErr = fmt.Errorf("voice: stop chat %d: %w", chatID, err)
	}
	// Leave the Telegram group call itself: ntgcalls Stop only
	// kills the media leg, the assistant participant remains
	// joined until TDLib leaveGroupCall runs in the core.
	if m.leave != nil || m.leaveAssistant != nil {
		// Leave ASYNC: the core may be blocked waiting for this
		// vc.stop response, so a synchronous LeaveRequest back
		// into the core deadlocked for the full deadline and
		// blocked the next /play (2026-12-12). Feed and media
		// leg are already stopped above; only the participant
		// leave trails. Guard: if a new call joined meanwhile,
		// do not leave it.
		leave, leaveAssistant := m.leave, m.leaveAssistant
		go func() {
			if _, ok := m.Get(chatID); ok {
				log.Printf("voice: skip leave chat %d, new call already joined", chatID)
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var lerr error
			if leaveAssistant != nil {
				lerr = leaveAssistant(ctx, chatID, assistantID, groupCallID)
			} else {
				lerr = leave(ctx, chatID, groupCallID)
			}
			if err := lerr; err != nil {
				log.Printf("voice: leave group call chat %d (group_call_id %d): %v", chatID, groupCallID, err)
			} else {
				log.Printf("voice: left group call chat %d (group_call_id %d)", chatID, groupCallID)
			}
		}()
	} else {
		log.Printf("voice: WARNING no LeaveFunc wired; assistant stays in VC chat %d", chatID)
	}
	return stopErr
}

// Get returns a copy of the call record for chatID, if one exists.
func (m *Manager) Get(chatID int64) (Call, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, ok := m.calls[chatID]
	if !ok {
		return Call{}, false
	}
	return *call, true
}

func (m *Manager) StreamStats(chatID int64) (frames int64, bytes int64, bps float64, state string, paused bool, ok bool) {
 m.mu.Lock(); defer m.mu.Unlock(); c,ok:=m.calls[chatID]; if !ok {return 0,0,0,"idle",false,false}
 if c.feed!=nil {frames,bytes,bps=c.feed.Stats()}
 return frames, bytes, bps, fmt.Sprint(c.State), c.Paused, true
}
// ChatIDs returns the chat ids with a call record.
func (m *Manager) ChatIDs() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]int64, 0, len(m.calls))
	for id := range m.calls {
		ids = append(ids, id)
	}
	return ids
}

// Time returns the playback clock of chatID in milliseconds.
func (m *Manager) Time(chatID int64) (uint64, error) {
	if _, err := m.requireCall(chatID, "time"); err != nil {
		return 0, err
	}
	return m.client.Time(chatID)
}

// Close stops every call and destroys the ntgcalls instance.
func (m *Manager) Close() {
	ids := m.ChatIDs()
	for _, id := range ids {
		_ = m.Stop(id)
	}
	m.client.Close()
}

func (m *Manager) requireCall(chatID int64, verb string) (*Call, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, ok := m.calls[chatID]
	if !ok {
		return nil, fmt.Errorf("voice: %s chat %d: no active call", verb, chatID)
	}
	return call, nil
}

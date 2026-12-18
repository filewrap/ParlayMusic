# Live Voice (Gemini Live) — unification step 3

Parlay's Python voice pipeline (`voice/` + `audio/`) ported whole
into the backend: `services/backend-go/internal/livevoice`, with
the `/live` + `/tem` command surface in core-cpp and capture/
playout on the existing ntgcalls path (`internal/voice` frames
callback + external-frame push).

## Commands

| Command | What |
|---|---|
| `/live join` (`start`, `on`) | Join the VC if needed, engage AI voice. Music pauses; it resumes on `/live stop`. |
| `/live stop` (`leave`, `off`) | Disengage AI voice. The call stays joined; paused music resumes. |
| `/live status` (or bare `/live`) | Rich status card: state, transport, model, voice, participants, speaker, music state. |
| `/live persona [1-30 \| voice name]` | List/pick one of the 30 voice templates. Applies next join while running. |
| `/live persona custom <text>` / `clear` | Custom persona text (Hindi-only rule still appended) / clear it. |
| `/live transport [auto\|token\|apikey]` | Transport preference, persisted per chat. |
| `/tem [1-30 \| voice name]` | Parlay's template command; same pick as `/live persona`. |

State changes follow the VC permission model (`canManageVc`:
admin_mode); status is open to everyone. Buttons on the cards do
the same things; the selected voice/transport is marked ✓ and
styled Success, Stop is Danger, Join is Success.

While AI voice is engaged, `/play` preempts it (music takes the
output, the AI session stays open); `/stop` or queue drain hands
the output back to the AI and the call stays joined.

## Transports

Two legs, either alone works, neither configured = `/live`
refuses with the env names to set:

1. **Live-token (primary)** — ephemeral token from a mint
   endpoint, raw WebSocket to
   `BidiGenerateContentConstrained` (v1alpha). If the mint
   response carries `{"model": "..."}`, the session opens with
   that model (Parlay ignored it; that bug is fixed).
2. **API-key (fallback)** — `BidiGenerateContent` over a raw
   WebSocket, key in the `x-goog-api-key` header. Parlay used
   the google-genai SDK here; the wire protocol is identical,
   and speaking it directly gives this leg context injection
   (speaker/roster notes), which the SDK leg silently lacked.

`auto` tries token first, then API key. A pinned preference
(`token`/`apikey`) does not fall back at open, but a quota
failure (RESOURCE_EXHAUSTED / 429 / quota close) auto-retries
the other transport once, including mid-session. Reconnects:
5 (token) / 3 (API key), exponential backoff 0.5s→8s, session
resumption handle replayed when the server gave one.

## Config (env only; secrets never logged or returned)

```
GEMINI_LIVE_TOKEN_URL=        # mint endpoint (POST -> {"token","model"})
GEMINI_LIVE_TOKEN_TTL=1500    # token cache TTL seconds
GEMINI_LIVE_TOKEN_WARMUP_URL= # optional warm-up GET (Cloudflare cookies)
GEMINI_LIVE_TOKEN_USER_AGENT= # optional mint header overrides
GEMINI_LIVE_TOKEN_REFERER=
GEMINI_API_KEY=               # API-key leg (or GOOGLE_API_KEY)
GOOGLE_API_KEY=
GEMINI_LIVE_MODEL=            # default gemini-2.5-flash-native-audio-preview-12-2025
GEMINI_LIVE_TRANSPORT=auto    # auto | token | apikey
```

`GEMINI_MODEL` is the classifier model and is deliberately not
used for Live. Dead Parlay config (`GEMINI_VOICE`,
`GEMINI_PERSONA`) is not carried; voice/persona is the per-chat
template pick, persisted in the store (`livevoice` bucket).

## Audio path

- Capture: ntgcalls frames callback (playback mode = inbound
  participant audio; own loopback never arrives there), armed
  via `SetStreamSources(playback, speaker external 48k stereo)`.
  Bounded 400 ms queue, drop-oldest, resampled 48k stereo →
  16k mono for Gemini.
- Playout: Gemini 24k mono → jitter buffer (200 ms cushion,
  6 s ceiling, re-arm on underrun, turn-boundary mark-ready) →
  paced 10 ms pump → external-frame push. The pump only sends
  while the arbiter grants the output to the AI, so it never
  interleaves with the music DSP feed.
- Arbiter: one producer holds the call output. AI engage pauses
  music (room clock + feed); music bind preempts AI (reply
  flushed, session stays open); release resumes the paused
  producer.
- Speaker detection: core feeds TDLib
  `updateGroupCallParticipant` (assistant session) over
  `livevoice.participant` — SSRC (`audio_source_id`), speaking
  flag, join/leave (empty `order` = left). Inbound frame SSRCs
  map to participants; speaker/roster context is injected on
  both transports.
- Turn shaping: 200 ms silence gap per reply, interruption
  flush, self-mute between turns (unmute only while replying),
  speaking announcement throttled to once per 30 s (in-call
  only; the group chat gets join/leave and failure notices).

Capture stays armed for the call's lifetime once armed
(ntgcalls has no documented disarm shape); frames are dropped
consumer-side when no live session is engaged.

## IPC

`livevoice.join/leave/status/persona/transport` plus
`livevoice.participant` (core→backend roster feed; added
because speaker detection needs it). Contract:
`contracts/ipc.json`, protocol rows 71–76 in
`contracts/uds-protocol.md`. Events: `LiveVoiceState`,
`LiveVoiceParticipant`, `LiveVoiceSpeaking`.

## Verification status

Unit tests cover buffers/jitter, resampler, arbiter
(preempt/resume/forget, pause-hook deadlock regression),
templates, transport selection + quota retry with fakes,
session manager, service (join/leave/music arbiter, persona/
transport persistence, participant context, loss cleanup,
secret-free status), token mint/cache/model, and the Gemini
WebSocket wire against a local test server. C++ is
syntax-checked. Live VC/Gemini behaviour needs the phone test
on the VPS with real sessions and credentials — see the step 3
report for the exact sequence.

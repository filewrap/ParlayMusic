# Parlay — Architecture (unified stack)

Date: 2026-12-09, step 8. `FINAL-ARCHITECTURE.md` is the locked
design record (historical); this file is the as-built summary.
`CURRENT-STATE.md` carries counts, gates, and known gaps.

```
Telegram ──TDLib── core-cpp ──UDS 117 actions── backend-go ──UDS── ml-python
                     │  state.json                 │ bbolt            │ NeuroSync
                     │  127.0.0.1:8080 (legacy)    │ 127.0.0.1:8081   │ Gate+Compass
                     └─ rich tabak engine          ├─ ntgcalls (cgo) + parlay-dsp
                                                   ├─ yt-dlp daemon (stdio)
                                                   ├─ bgutil PO-token :4416
                                                   ├─ Mini App bundle + /api/* gateway
                                                   └─ slskd (opt-in) :5030
```

- **core-cpp** owns all Telegram I/O: dual TDLib 1.8.69 sessions
  (bot + assistant, build-time linked, schema vendored at
  `contracts/td_api.tl`), dispatcher/permissions, rich-message
  engine with classic fallback, membership/activity intake.
  Core state is one JSON file (`data/state.json`); there is no
  Mongo/Redis anywhere in the stack.
- **backend-go** owns playback state: rooms/queue (single room
  manager), resolvers (InnerTube + PO-token, JioSaavn/Lemonic,
  NetEase, Deezer, Navidrome, Soulseek via slskd, Spotify,
  TikTok, radio), downloads, share/vote, quality/Opus config,
  listen rooms, Gemini Live voice (`internal/livevoice`, capture
  and playout on the ntgcalls path, arbiter vs music), and the
  Compass/ML broker with bbolt interaction outbox. Voice audio
  runs in-process: ntgcalls via cgo (patched 3.0.5, Opus-encoder
  API) + `parlay-dsp` Rust DSP (`-tags parlaydsp`).
- **ml-python** is the third process: NeuroSync recommender,
  Gate, and Compass (step 5 worker in-process), one UDS socket,
  backend-go sole client. No Telegram credentials; pushes return
  as events and the core renders rich cards. Scheduler jobs run
  here; catalog truth is the backend's `catalog.upsert` feed.
- **Mini App** (`services/miniapp`, React/Vite): 2D liquid-glass
  player primary, 3D room scene click-to-view. Backend serves the
  bundle and the `initData`-authenticated `/api/*` gateway
  (rooms, search, WS sync with one-time tickets, ML/Compass).
  Legacy `/api/v1` is loopback-peer-only; see CURRENT-STATE.
- **Sidecars**: bgutil PO-token provider (unauthenticated, hence
  loopback/compose-internal only; down = tokenless resolves) and
  the persistent yt-dlp daemon (pinned version, warm at boot).
  slskd is opt-in.
- **Config**: `parlay.toml` shared by core + backend (both parsers
  know each other's tables: `[telegram]`, `[ipc]`, `[backend]`),
  env overrides win, secrets only in `.env`. ml-python is
  env-only. Examples: `.env.example`, `parlay.toml.example`.
- **Dead code**: `services/audio-fx-rust` (DSP port source only,
  excluded from all build/run paths).

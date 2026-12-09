# Parlay

Telegram music bot, unified stack (unification steps 0–6 merged;
step 8 docs/topology cleanup). Mechanism only below — what is not
proven live is stated as such.

## Stack

| Piece | What it does |
|---|---|
| `services/core-cpp` (C++20) | Dual TDLib 1.8.69 sessions (bot + assistant), command dispatcher, permissions, rich-message (tabak) engine. Only process that talks to Telegram. Legacy HTTP on `127.0.0.1:8080` (loopback bind; health checks are its only live consumer). |
| `services/backend-go` (Go) | Playback/queue/rooms, resolvers, downloads, Spotify, radio, share, voting, FX/DSP control, listen rooms + Mini App gateway, Gemini Live voice, Compass/ML broker. Answers all **117 IPC actions** (`contracts/ipc.json` v0.4.0) over UDS `data/parlay-backend.sock`. bbolt store `data/parlay.db`. HTTP gateway default `127.0.0.1:8081`. |
| `services/ml-python` (Python) | NeuroSync recommender + Gate + Compass in one process, UDS `data/parlay-ml.sock`, backend-go is its only client. Never receives `BOT_TOKEN`/`API_HASH`. Down = `ml.*`/`compass.*` answer `engine_unavailable`, playback unaffected. |
| `services/miniapp` (React/Vite) | Mini App: 2D liquid-glass player primary, 3D room scene click-to-view. Served by backend-go; `/api/*` requires Telegram `initData` auth. |
| `services/parlay-dsp` (Rust) | In-process DSP linked into backend-go (`-tags parlaydsp`). |
| bgutil sidecar | PO-token provider on `127.0.0.1:4416` (bare metal) / compose-internal only. Down = tokenless YouTube resolves. See `docs/PO-TOKEN.md`. |
| yt-dlp daemon | Persistent `scripts/yt_dlp_worker.py` spawned by backend-go at boot (pinned yt-dlp in `scripts/yt-dlp-venv`). |
| slskd (opt-in) | Soulseek daemon, only with `--profile full` (compose) or `SLSKD_ENABLED=1` (bare metal). |

`services/audio-fx-rust` is dead code kept as the DSP port source
only — not built or run. There is no Mongo/Redis and no
inter-service HTTP mesh; state is bbolt (backend) + `data/state.json`
(core boot/ephemeral keys) + ml-python's own files under `data/`.

Rich messages: replies/cards are TDLib rich documents (headings,
tables, collapsibles, styled buttons) with classic fallback on
failure — `docs/RICH-MESSAGES-GUIDE.md`. Live voice: `/live`
(Gemini Live in the VC, token + API-key transports) —
`docs/LIVE-VOICE.md`. Commands: `COMMANDS.md`. Current state and
known limits: `CURRENT-STATE.md`. Architecture: `ARCHITECTURE.md`.

## Run

Docker (builds everything from a fresh clone; credentials from `.env`):

```bash
cp .env.example .env   # fill BOT_TOKEN, API_ID, API_HASH, OWNER_ID, PARLAY_TOKEN
docker compose up --build          # add --profile full for slskd
```

Bare metal:

```bash
cp .env.example .env   # fill as above
cp parlay.toml.example parlay.toml   # optional; defaults apply without it
./scripts/fetch-deps.sh   # pinned TDLib + ntgcalls; checks all apt prereqs up front
./install.sh              # venvs (yt-dlp + ml-python), slskd fetch, .env checks
./build.sh                # dsp, backend, core, bgutil sidecar, Mini App (Node >= 22)
./start.sh                # pot + ml + backend + core (+ slskd if enabled)
./status.sh ; ./stop.sh
```

Full guide: `INSTALL.md`.

## Limits, stated plainly

- End-to-end live proof (real VC audio, rooms on phones, Gemini
  Live, ML push) is step 9 and has not happened on this branch yet.
- Legacy `/api/v1` (backend) is unauthenticated but loopback-peer
  only; a public Mini App reverse proxy must explicitly block it.
- Spotify OAuth callback is manual: nothing listens on
  `http://127.0.0.1:8080/callback`; the code is pasted back.
- Key-gated paths (Deezer ARL, NetEase `MUSIC_U`, AudD, Lemonic,
  Soulseek account, Gemini) fail honestly when unconfigured.
- Lossy-fallback prompt is wired in the core, but the Soulseek
  resolver cannot detect lossy-only results yet, so the prompt
  does not trigger from Soulseek downloads today.

## License

TBD — do not pick one until the GPL/AGPL port question in
`PORT_MAP.md` is settled. Until then this tree is unlicensed.

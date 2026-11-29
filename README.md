# Parlay 🎵

**Parlay isn't just a normal bot — it's a Mixture-of-Experts of languages:
Go, Rust, C++, JavaScript / TypeScript — in one Telegram music bot.**

- **Group management** — admin / sudo / auth users, chat settings, broadcast
- **Anonymous music sharing** — share a track via a unique link, no identity attached
- **Downloads** — YouTube, Spotify, NetEase, Deezer, TikTok, Navidrome/Soulseek
- **Streaming** — voice-chat streaming, live radio, inline search & play
- **GUI + webapp playing** — Telegram Mini App: now-playing, queue, search, controls, lossless FLAC stream
- **Audio FX** — Slow+Reverb, Nightcore, Bass Boost, 8D, speed (Rust `parlay-dsp`)
- **Voice quality** — `/quality` menu: 192k / 256k / 320k Opus profiles, per-chat DSP off switch
- **Spotify intelligence** — profanity / AI-lyrics filter, auto-skip disliked tracks

## Install

One-click, from the v0.3.1 release tarball (prebuilt 2-process engine —
core-cpp + backend-go over UDS, bbolt store, parlay-dsp, Mini App):

```bash
curl -LO https://github.com/filewrap/ParlayMusic/releases/download/v0.3.1/parlay-v0.3.1-linux-x86_64.tar.gz
tar -xzf parlay-v0.3.1-linux-x86_64.tar.gz
cd parlay-v0.3.1-linux-x86_64 && ./install.sh && ./start.sh
```

> The v0.3.1 tarball predates the fixes on `main` listed under
> [Status](#status) (PO-token sidecar, `/quality` menu, first-frame
> playback gate, mweb YouTube path). Until v0.3.2 is cut, build from
> the repo to get them.

Build from the repo (`main`):

```bash
git clone https://github.com/filewrap/ParlayMusic.git && cd ParlayMusic
cp .env.example .env               # fill in BOT_TOKEN, API_ID, API_HASH, OWNER_ID, PARLAY_TOKEN
cp parlay.toml.example parlay.toml # optional: defaults apply without it
python3 -m venv scripts/yt-dlp-venv && scripts/yt-dlp-venv/bin/pip install yt-dlp
./build.sh    # core-cpp, backend-go (-tags parlaydsp), parlay-dsp, Mini App, bgutil POT sidecar (Node >= 22)
./start.sh    # POT sidecar -> backend (UDS socket) -> core; ./status.sh, ./stop.sh
```

Manual equivalent (backend first — it creates the UDS socket the core connects to):

```bash
cd services/backend-go && go build -tags parlaydsp -o parlay-backend ./cmd/backend && ./parlay-backend &
cd ../core-cpp && cmake -B build && cmake --build build && ./build/parlay-core
```

`-tags parlaydsp` is required: without it the backend logs
"parlay-dsp NOT linked" and every play fails with `dsp.ErrUnavailable`.

First login of the assistant (userbot) account: `python3 scripts/tdlib_login.py`
(phone/code/2FA or QR) writes the TDLib session to `data/tdlib`.
Full guide (prereqs, systemd, troubleshooting): [INSTALL.md](INSTALL.md).

## Architecture (one line each)

Two processes plus a warm daemon — no inter-service HTTP, no Mongo/Redis,
no subprocess per call. See [FINAL-ARCHITECTURE.md](FINAL-ARCHITECTURE.md)
(the locked architecture) and [ARCHITECTURE.md](ARCHITECTURE.md).

| Piece | Language | Does |
|---|---|---|
| `services/core-cpp` | C++20 | Bot core / router: commands, permissions, routing, token-bucket rate limits, UI cards; dual TDLib 1.8.69 sessions (bot + assistant, build-time linked); runs the `joinVideoChat` side of the voice handshake. Small HTTP listener on `:8080` serves `GET /healthz` for `start.sh` / compose readiness. |
| `services/backend-go` | Go (cgo) | Unified backend: all IPC actions over UDS — rooms/queue, native resolvers (YouTube InnerTube, JioSaavn, NetEase, Deezer, Navidrome, Soulseek via slskd, Spotify, TikTok, radio), downloads, lyrics, AudD recognition, Spotify watch/classifier, share links, voting queue, search, Mini App HTTP + FLAC stream; in-process patched ntgcalls 3.0.5 (Opus); bbolt store `data/parlay.db` |
| `services/parlay-dsp` | Rust | `libparlay_dsp.so`, linked into the backend (`-tags parlaydsp`): real-time FX + resampling |
| `services/miniapp` | TypeScript | Telegram Mini App / web player |
| `scripts/yt_dlp_worker.py` | Python | Persistent yt-dlp daemon (warm fallback resolver/downloader, mweb client), started once by the backend |
| bgutil POT sidecar | Node >= 22 | Optional: mints YouTube PO tokens on `127.0.0.1:4416`; the backend degrades to tokenless resolves without it |
| slskd | — | Optional Soulseek daemon on `:5030` |
| `services/audio-fx-rust` | Rust | Port reference for `parlay-dsp` only — not built, not run |

The core and the backend talk over one persistent Unix Domain Socket,
`data/parlay-backend.sock` (length-prefixed binary frames carrying JSON
envelopes, [`contracts/uds-protocol.md`](contracts/uds-protocol.md)).
Request/response shapes: [`contracts/ipc.json`](contracts/ipc.json).
Command/callback routing: [`contracts/routing-table.md`](contracts/routing-table.md).

## Status

**Latest release: v0.3.1 (2026-11-05).** `main` is ahead of it with:

- **YouTube PO tokens** — bgutil sidecar lifecycle in `build.sh` /
  `start.sh` / `stop.sh` / `status.sh`; per-video token cache (6 h);
  graceful tokenless fallback.
- **`/quality` menu + `/quality off|on`** — voice-profile presets
  (`ultra_320k` / `high_256k` / `standard_192k`), bitrate / frame pickers,
  per-chat DSP switch that restores the stock Opus defaults without
  leaking a previous chat's config.
- **Playback honesty gate** — a track is only reported as playing once
  the first real PCM frame reaches the voice feed (`WaitForFrames`);
  HTTP streams are spooled to a seekable temp file for DSP probing.
- **YouTube resolver** — yt-dlp daemon pinned to the `mweb` client
  (format `251/bestaudio/best`); the NubCoders and ANDROID fallbacks
  were removed. Resolution now fails honestly when no verified audio
  stream exists.

What is still open — host-gated proofs, key-gated providers, and the
remaining code clean-ups — is tracked in one place: **[PENDING.md](PENDING.md)**.
`REMAINING.md`, `CURRENT-STATE.md` and the older phase reports are
historical records; where they disagree with this README or
`PENDING.md`, the newer files win.

## Docker

`docker-compose.yml` describes the 2-process engine (`backend-go` +
`core-cpp` sharing the `parlay-data` volume, optional `slskd` under
`--profile full`). It has not yet been run end to end on a Docker host —
see PENDING.md. The native `./start.sh` route is the verified one.

## Configuration

No secrets are committed. Two config surfaces:

- `.env` (from `.env.example`) — credentials, endpoints, paths. Required
  to start: `BOT_TOKEN`, `PARLAY_TOKEN`; plus `API_ID` / `API_HASH` for
  TDLib and `OWNER_ID` for the permission model.
- `parlay.toml` (from `parlay.toml.example`) — rate limits, timeouts,
  quality, limits. Optional; a `PARLAY_*` env var always wins over it.

The Spotify per-user OAuth redirect URI must be exactly
`http://127.0.0.1:8080/callback`. Never commit `.env` (see `.gitignore`).

## License

TBD — this tree is unlicensed until the port-licensing question in
`PORT_MAP.md` is settled.

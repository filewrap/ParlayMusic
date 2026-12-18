# Parlay — Current State

Date: 2026-12-09 (unification step 8, branch base `be531f8`:
steps 0–6 merged). This file describes the tree as it is; older
phase documents are historical and carry a superseded banner.
Step 7 (source re-check ports) runs in parallel and may add IPC
actions — counts below are this branch's, reconciled at merge.

## Stack (actual processes)

| Process | Socket / port | State |
|---|---|---|
| core-cpp | UDS client → `data/parlay-backend.sock`; legacy HTTP `127.0.0.1:8080` (loopback bind) | `data/state.json` (boot/ephemeral keys), TDLib sessions `data/tdlib-bot`, `data/tdlib` |
| backend-go | UDS server `data/parlay-backend.sock`; HTTP `127.0.0.1:8081` default (`PARLAY_HTTP_ADDR`) | bbolt `data/parlay.db` |
| ml-python | UDS `data/parlay-ml.sock` | `data/ml/`, Compass `data/compass.sqlite3` + `data/compass-models/` |
| bgutil PO-token | `127.0.0.1:4416` bare metal; compose-internal, no host port | none |
| yt-dlp daemon | stdio pipes to backend-go | none |
| slskd (opt-in) | `127.0.0.1:5030/5031` host-published in compose; backend reaches `slskd:5030` | `data/slskd` / volume |

No Mongo, no Redis: the core Store is JSON-file only
(`services/core-cpp/src/store.hpp`; the Mongo/Redis wire clients
were deleted in Phase 4 and `MONGO_URI`/`REDIS_URL` have no reader).
`services/audio-fx-rust` is dead port-source code, excluded from
compose/build/launchers/release.

## IPC contract

`contracts/ipc.json` v0.4.0, **117 actions**: vc 22, download 11,
spotify 11, ml 11, listenroom 14, compass 9, livevoice 6,
activity 5, radio 4, netease 3, library 3, gui 2, lemonic 2,
search 2, share 2, membership 2, audio/cache/chat/fx/mix/po/
quality/queue 1 each. Transport: length-prefixed JSON envelopes
over the two UDS sockets (`contracts/uds-protocol.md`). The old
65/66/69 counts in phase docs are historical.

## What is built

- **Rich tabak** (step 1): TDLib rich documents + styled buttons,
  classic fallback. Guide: `docs/RICH-MESSAGES-GUIDE.md`.
- **PO-token** (step 2): bgutil 2.0.2 sidecar, mweb + ANDROID_VR
  legs, pinned yt-dlp. `docs/PO-TOKEN.md`.
- **Live voice** (step 3): `/live`, `/tem`, Gemini Live token +
  API-key transports, arbiter vs music. `docs/LIVE-VOICE.md`.
- **Listen rooms + Mini App** (step 4): `initData`-authenticated
  `/api/*` gateway + WebSocket sync; 2D liquid-glass player
  primary, 3D scene click-to-view. Mini App and DSP are built
  (older "not built" lines are stale).
- **Compass + membership/activity** (step 5), **Parlay-ML**
  (step 6): NeuroSync/Gate/Compass in ml-python, backend broker +
  bbolt interaction outbox, companion commands (`/mood`, `/never`,
  `/anchor`, `/adventurous`, `/why`, `/digest`, `/journal`,
  `/listen`, `/compass`).

## Resolved doc conflicts (step 8)

- **IPC count**: 117 (v0.4.0), above.
- **Maintenance gate**: `/maintenance` toggle is **owner-only**;
  while maintenance is on, **sudo** (owner included) passes and
  everyone else is silently denied (`dispatcher.cpp` Perm::Owner
  on the command, `maintenanceOn() && !isSudo(...)` on the gate).
- **Lossy-fallback prompt**: core prompt + callbacks are wired and
  the backend run record carries `lossy_available`, but the
  Soulseek resolver is lossless-only with no lossy-only detection,
  so `lossy_available` stays false and the prompt does not trigger
  from Soulseek today (`internal/download/soulseek.go`).
- **Mini App / DSP**: both built and in the Docker image / build.

## Legacy surfaces and their gates

- Core `:8080`: loopback bind (step 8). Only live consumers are
  local health checks (`start.sh`/`status.sh`/compose). GET state
  views are unauthenticated; POST join/mute need `X-Parlay-Token`
  when `PARLAY_TOKEN` is set. Spotify's
  `http://127.0.0.1:8080/callback` redirect is **not** served
  here — the OAuth code is pasted back manually.
- Backend legacy `/api/v1`: unauthenticated, **loopback peers
  only** (403 otherwise, step 8). A same-host reverse proxy
  forwards from loopback, so a public Mini App proxy must block
  `/api/v1` explicitly. The authenticated surface is `/api/*`.

## Known gaps

- Step 9 E2E (real VC, phones, live voice, ML push, restart
  resilience, fresh-clone VPS build) not yet run on this branch.
- `/autoplay` command state vs backend room flag: see
  `COMMANDS.md` row (core-side setting; `vc.autoplay` exists).
- httpapi Go tests need the ntgcalls cgo header tree
  (`refs/ntgcalls`) present; without it that package's tests do
  not build in a bare checkout.

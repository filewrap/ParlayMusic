# Parlay Mini App — listen rooms (step 4)

React + Vite static app, served by the Go backend
(`services/backend-go/internal/httpapi`, bundle dir from
`PARLAY_MINIAPP_DIR` / `[backend] miniapp_dir`, auto-search
`services/miniapp/dist`). The Docker image builds it in the
`miniapp` stage and copies `dist/` to `/app/miniapp/dist`.

Primary surface is the 2D liquid-glass music player: now playing,
synchronized progress, pause/resume/skip, queue, search, rooms
list, people/moderation, room settings, and ML picks wired to
`/api/ml/picks`. The Parlay three.js 3D room scene is a
click-to-view toggle in the same app (lazy chunk, never the
default route) with presence avatars and WASD/tap movement.

Telegram theme params drive the palette (light/dark aware).
Auth is Telegram `initData` validated server-side
(`POST /api/auth` → bearer session); room state syncs over
WebSocket with one-time tickets — no polling for room state.

## Gateway endpoints used (`/api/*`, initData-authenticated)

| UI | Endpoint |
|---|---|
| Auth | `POST /api/auth` |
| Rooms list / create | `GET /api/rooms`, `POST /api/rooms` |
| Join / snapshot / actions | `POST /api/rooms/{id}/join`, `GET /api/rooms/{id}`, `POST /api/rooms/{id}/actions` |
| Search | `GET /api/search?q=` |
| WS ticket + socket | `POST /api/ws-ticket`, `GET /api/rooms/{id}/ws?ticket=` |
| ML picks (placeholder until Compass lands) | `GET /api/ml/picks` |
| Compass preferences/feedback/reset/delete | `/api/compass*` (501 until step 5) |

Personal rooms play through the synchronized YouTube player
(authoritative server timeline, consent-gated local playback).
Group rooms control the voice-chat playback through the same
actions; the Mini App does not play group audio locally.

## Build / test

```sh
services/miniapp/build.sh   # npm install once + typecheck + build
npm test                    # vitest: api + timeline ports
npm run dev                 # vite dev server (?api= overrides origin)
```

## Config

- `BOT_TOKEN` (backend env) — validates `initData`; unset = `/api/*` 503.
- `PARLAY_MINI_APP_URL` — public HTTPS Mini App URL (BotFather);
  its origin is the default gateway allowlist.
- `PARLAY_ALLOWED_ORIGINS` — exact HTTPS origins for `/api/*`
  (empty = Mini App URL origin, else same-origin only).
- `PARLAY_BOT_USERNAME` — `t.me/<name>?startapp=<room>` links.
- `PARLAY_HTTP_ADDR` — backend HTTP listen (default
  `127.0.0.1:8081`). Public HTTPS must come from a trusted
  reverse proxy; the proxy must not expose legacy
  unauthenticated `/api/v1`.

## Honest state

- Compass/ML picks are wired to the API but return
  `not_configured` / 501 until the Compass step lands — no
  fake picks are shown.
- Group-room playback drives the VC through the backend
  bridge; live VC proof needs a real group voice chat.

# Parlay — PENDING.md (current source of truth for open work)

Date: 2026-11-29. Base: `main` at `eebf71e` (v0.3.1 + post-release
fixes). This file replaces `REMAINING.md` (Phase 7, old 12-service
topology) as the list of what is actually left. Tick items here as
they close; keep evidence (log line, test count, commit) next to the tick.

## A. Host-gated — needs a real VPS + accounts, cannot be proven in a sandbox

- [ ] **A1. Live voice proof.** On a host with open UDP/TCP to Telegram
      DCs, an authorized assistant session (`scripts/tdlib_login.py`)
      and the patched `libntgcalls.so`:
  - [ ] `/play <youtube query>` → audible audio in a real group call
  - [ ] track 2 of a queue becomes audible (backend auto-advance event)
  - [ ] `/skip`, `/pause`, `/resume`, `/seek` act on the audible stream
  - [ ] `/speed`, `/bass`, an FX preset audibly change the stream (parlay-dsp)
  - [ ] `/quality ultra_320k` vs `/quality off` on the next join
        (then decide whether `ultra_320k` becomes the default)
  - [ ] backend stopped → `/play` answers the honest error, never "Now playing"
  - [ ] with the POT sidecar down, YouTube still resolves (tokenless path)
- [ ] **A2. `docker compose up --build`** once on a Docker host, then
      `docker compose --profile full up` with slskd. Check: backend
      socket healthcheck passes, core `/healthz` 200, `/play` works.
      Note: compose does not run the bgutil POT sidecar — the containers
      resolve YouTube tokenless unless one is added.

## B. Key-gated — code paths exist and fail honestly without the key

| Feature | Needs (in `.env`) |
|---|---|
| Owner / sudo permission model | `OWNER_ID`, `SUDO_IDS` |
| Spotify metadata + per-user OAuth / watch | `SPOTIFY_CLIENT_ID`, `SPOTIFY_CLIENT_SECRET` |
| `/recognize` (AudD) | `AUDD_API_TOKEN` |
| AI lyrics classifier | `GEMINI_API_KEY` |
| Genius / Musixmatch lyrics (LRCLib works without) | `GENIUS_ACCESS_TOKEN`, `MUSIXMATCH_API_KEY` |
| Deezer full tracks (dropped for now) | `DEEZER_ARL` |
| NetEase direct URLs (mirror works) | `NETEASE_MUSIC_U` |
| Soulseek search/download | slskd + `SLSKD_API_KEY`, `SLSKD_ENABLED=1`, `SLSKD_SLSK_USERNAME` / `SLSKD_SLSK_PASSWORD` |
| Navidrome | `NAVIDROME_URL`, `NAVIDROME_USER`, `NAVIDROME_PASSWORD` |

## C. Code — verify against the tree first, then fix (each needs a build + test run)

These were flagged in earlier phase reports. Some may already be closed
by Phase 4+ work; confirm before changing anything.

- [ ] **C1. Core store remnants.** `services/core-cpp/src/store.*` and
      `scram.*` (Mongo SCRAM auth) are still in the tree, while
      `.env.example` says Phase 4 removed every `MONGO_URI` / `REDIS_URL`
      reader. Confirm nothing links `scram.cpp`; delete it and any
      Mongo/Redis branches in `store.cpp`, keep the JSON-file store (or
      move core keys into the backend's bbolt over UDS).
- [ ] **C2. Core HTTP listener scope.** `http_server.cpp` / `core_api.cpp`
      on `:8080` are used for `GET /healthz` by `start.sh`,
      `status.sh` and compose. Either shrink it to `/healthz` only
      (drop the legacy `/api/*` surface), or move readiness to the UDS
      `ping` action and delete the listener — then update `start.sh`,
      `status.sh` and the compose healthcheck in the same commit.
- [ ] **C3. `vc.join` without a deadline.** Earlier reports: ntgcalls
      Connect could block > 60 s on a bad SDP and leak a goroutine.
      Confirm `join` runs under `context.WithTimeout(PARLAY_TIMEOUT_JOIN_MS)`
      and that a timed-out join tears down the ntgcalls call.
- [ ] **C4. Restart-volatile state.** Download runs/prefs and the
      library index were in-memory singletons (lost on backend restart).
      Persist prefs + library index to bbolt; runs may stay volatile.
- [ ] **C5. Mini App auth.** No Telegram `initData` HMAC validation
      in-tree; the Mini App is loopback-only by default. Add
      `initData` validation (HMAC-SHA256 with the bot token, `auth_date`
      max age) before exposing it beyond loopback.
- [ ] **C6. Dead tree.** Remove `services/audio-fx-rust` once
      `parlay-dsp` covers every preset it implemented.
- [ ] **C7. `.env.example` wording.** `PARLAY_TOKEN` and `PORT`
      comments still describe the old HTTP API role.

## D. Docs + release housekeeping

- [x] README synced with the shipped engine (this branch).
- [x] `docker-compose.yml`: Soulseek credentials moved to the slskd
      container (`SLSKD_SLSK_USERNAME` / `SLSKD_SLSK_PASSWORD`); the
      dead `SLSKD_USER` / `SLSKD_PASS` backend vars removed (this branch).
- [ ] `CURRENT-STATE.md` (2026-11-03, Phase 3) — add a superseded note
      or regenerate it from the current tree (it still says the Mini App
      and DSP are not built and launchers are old).
- [ ] `RELEASE.md` — the v0.3.1 section calls NubCoders the primary
      YouTube resolver; add an "Unreleased / v0.3.2" section noting its
      removal and the mweb + PO-token path.
- [ ] **Cut v0.3.2**: bump `VERSION`, run `scripts/package-release.sh`
      (include the POT sidecar build step or document it), publish the
      tarball + `.sha256`, update the README install URL.

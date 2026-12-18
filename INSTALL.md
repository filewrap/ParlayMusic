# Parlay — Install guide (manual / VPS, repo checkout)

Parlay is a Telegram music bot: C++20 core + Go backend +
ml-python (NeuroSync/Gate/Compass) over Unix Domain Sockets, with
a non-YouTube media worker, a Mini App, and an embedded bbolt store — no
inter-service HTTP mesh, no Mongo/Redis. See CURRENT-STATE.md.
See `FINAL-ARCHITECTURE.md` for the locked architecture. This guide
covers the **repo-checkout install** on a plain Linux VPS.

> Prefer the repository checkout below for this branch. For a release
> install, set `PARLAY_RELEASE_SHA256` from a trusted release record
> before running `./install.sh`; do not take a digest from an
> untrusted mirror. A missing or mismatched digest stops extraction.
> The old v0.3.1 release does not represent this branch.

## Prereqs

| Requirement | Detail |
|---|---|
| OS / arch | Ubuntu 22.04+ or Debian 12, **x86_64** (the tarball ships x86_64 binaries + `.so` libs) |
| RAM | 2 GB minimum (core + backend + ML and optional slskd) |
| Disk | ~500 MB for the install, plus room for downloads under `data/` |
| Network | Outbound HTTPS (Telegram, YouTube/Spotify/NetEase, slskd upstream); **open UDP + direct TCP to Telegram DCs** if you want live voice chat (see Troubleshooting) |
| Tools | `curl`, `tar`, `flock` from util-linux, `python3` (+ `venv`/`pip`), `ffmpeg`, `go` 1.26, `cmake`, `make`, `g++` (C++20), `gperf`, `patch`, OpenSSL + zlib headers (TDLib), ALSA + PulseAudio + X11 family headers (ntgcalls), Rust/`cargo` (parlay-dsp), Node >= 22 (Mini App) |
| Accounts | A Telegram bot token from [@BotFather](https://t.me/BotFather), Telegram `API_ID`/`API_HASH` from [my.telegram.org](https://my.telegram.org) (needed for the TDLib voice backend), a Soulseek account if you want Soulseek downloads |

Install the tools on Debian/Ubuntu:

```bash
sudo apt update && sudo apt install -y curl tar util-linux python3 python3-venv python3-pip ffmpeg libopus0 cmake make g++ gperf patch libssl-dev zlib1g-dev libasound2-dev libpulse-dev libx11-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxcomposite-dev libxcursor-dev libxi-dev libxtst-dev
# scripts/fetch-deps.sh checks this whole set up front and lists
# anything missing with one apt line before downloading.
# libopus0 is explicit (Phase 5): libparlay_dsp.so links libopus.so.0
# directly; ffmpeg normally pulls it in, but a static ffmpeg would not.
# go 1.26 (go.mod requires it; https://go.dev/dl/):
curl -LO https://go.dev/dl/go1.26.0.linux-amd64.tar.gz
sudo tar -C /usr/local -xzf go1.26.0.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin
```

## Install from the repo

```bash
git clone https://github.com/filewrap/ParlayMusic.git && cd ParlayMusic
cp .env.example .env   # fill in BOT_TOKEN, API_ID, API_HASH, OWNER_ID, PARLAY_TOKEN
cp parlay.toml.example parlay.toml   # optional: defaults apply without it

# Optional worker for supported non-YouTube media sources
python3 -m venv scripts/yt-dlp-venv
scripts/yt-dlp-venv/bin/pip install 'yt-dlp==2026.12.06'

# Native dependencies (REQUIRED on a fresh clone): TDLib 1.8.72 and
# patched ntgcalls 3.0.5 are not in git (phase4/ and refs/ are
# gitignored). This downloads both pinned sources, verifies their
# SHA-256 checksums, applies the ntgcalls Opus patch, and builds
# phase4/tdlib-src/build/libtdjson.so.1.8.72 +
# refs/ntgcalls/shared-output/lib/libntgcalls.so. First run takes
# several minutes; re-runs are no-ops while the pins match.
# (Behind a proxy: prefix with http_proxy=... https_proxy=...)
./scripts/fetch-deps.sh
python3 scripts/check-td-schema.py   # rich emitter vs vendored 1.8.72 schema

# Rust DSP engine (the backend links it with -tags parlaydsp)
(cd services/parlay-dsp && cargo build --release --locked)

# build both processes
cd services/backend-go && CGO_ENABLED=1 go build -tags parlaydsp -o parlay-backend ./cmd/backend && cd ../..
cd services/core-cpp && cmake -B build && cmake --build build && cd ../..
```

Or skip the manual build entirely: `docker compose up --build`
builds core, backend (incl. Mini App + DSP), and ml-python
from a fresh clone — the Dockerfiles run
`scripts/fetch-deps.sh` (TDLib/ntgcalls) and `cargo build`
(parlay-dsp) inside the image builds, so no prebuilt `.so` needs to
exist in the checkout. Credentials still come from `.env`;
`--profile full` adds slskd.

The C++ HTTP bridge binds to container loopback in the backend's
network namespace. It has no host-published port. Only the gateway
on host loopback port 8081 should sit behind the Mini App HTTPS proxy;
never proxy legacy `/api/v1` routes. Set a shared `PARLAY_TOKEN` for
the private gateway-to-core bridge; only core `/healthz` works without
it. The backend’s separate legacy operator API is disabled unless you
set a dedicated `PARLAY_LEGACY_API_TOKEN`. See
[Local operator API](docs/LEGACY-OPERATOR-API.md).

For a bare-metal upgrade from older PID-only launchers, stop the old
services through their original supervisor after verifying ownership.
The new `stop.sh` refuses to signal live legacy PID records and never
kills by port. New receipts permit only a graceful TERM on the
recorded Linux process; a stubborn process or a partial startup must
be reviewed by the operator. Stop any previously started YouTube token
sidecar through its original supervisor; this version does not launch it.
[YouTube now uses official links and optional metadata only](docs/YOUTUBE.md);
no cookies or server-side audio extraction.

Then start everything with the launcher (ml + backend +
core, slskd if enabled):

```bash
./install.sh   # yt-dlp + ml-python venvs, .env checks
./build.sh     # dsp, backend, core, Mini App
./start.sh
```

Stop with `./stop.sh` (or Ctrl-C / `kill` on each process when run by
hand). Both processes log to stdout/stderr when run by hand;
redirect to files if you want persistent logs.

## Manual notes

- The optional media worker handles supported non-YouTube sources.
  The backend continues with other configured resolvers if the worker
  cannot start.
- The backend opens the bbolt store at `data/parlay.db` (0600 in a
  0700 `data/` dir) and listens on `data/parlay-backend.sock`.
  Override the data dir with `PARLAY_DATA_DIR` / `backend.data_dir`
  in `parlay.toml`.
- TDLib sessions live under `data/` too: `data/tdlib-bot` (bot
  session, token auth) and `data/tdlib` (assistant session), both
  0700. First assistant login: `scripts/tdlib_login.py` (phone →
  code → 2FA, or QR).
- slskd (Soulseek daemon) is opt-in: fetch the slskd release for
  linux-x64 from https://github.com/slskd/slskd/releases and place
  the `slskd` binary on PATH (or set `SLSKD_URL` to a running
  instance).
- The core's legacy `:8080` HTTP server binds **127.0.0.1 only**;
  the Mini App gateway uses its private, token-gated chat bridge.
  It does not serve the Spotify OAuth callback (code is pasted manually).
- ml-python never receives `BOT_TOKEN`/`API_HASH`: start.sh strips
  them, compose does not pass `.env` to it. `PARLAY_ML_ENABLED=0`
  skips it; playback is unaffected either way.
- Public Mini App: put a trusted HTTPS reverse proxy in front of
  `127.0.0.1:8081`. The proxy must forward the bundle + `/api/*`
  (initData-authenticated) and must **explicitly block
  `/api/v1`** — it is only for local operator use, not Mini App traffic.

## Ports / sockets

The core's private HTTP bridge is not published to the host in Compose.

| Thing | Address | Notes |
|---|---|---|
| core ↔ backend IPC | `data/parlay-backend.sock` (UDS) | backend creates/listens; core connects; `PARLAY_UDS_PATH` overrides |
| backend ↔ ml-python | `data/parlay-ml.sock` (UDS) | ml-python listens; backend is sole client; `PARLAY_ML_SOCKET` overrides |
| bbolt store | `data/parlay.db` (file, not a port) | backend state; core keeps `data/state.json` |
| core HTTP bridge | `127.0.0.1:8080` | loopback; token required except health |
| backend Mini App gateway | `127.0.0.1:8081` default | bundle + `/api/*` (initData) + opt-in local operator `/api/v1` (separate bearer token); `PARLAY_HTTP_ADDR`, empty disables |
| slskd | `127.0.0.1:5030/5031` published | Soulseek daemon web UI+API, opt-in |

## State and logs

Backend state lives in the bbolt store **`data/parlay.db`**;
the core keeps boot/ephemeral keys in `data/state.json`;
ml-python keeps its files under `data/ml/` + Compass SQLite.
There is no Mongo/Redis; `MONGO_URI` / `REDIS_URL` have no reader.
`data/` (store, downloads, TDLib sessions) is untouched by an
upgrade — back it up before one.

When run by hand, both processes log to stdout/stderr — redirect
them yourself (`>> logs/backend.log 2>&1`, `>> logs/core.log 2>&1`)
until the launcher rewrite restores `logs/<service>.log` files.

## systemd

> The unit below is a sketch, not a tested unit. The shape that fits
> the new layout is a oneshot unit that stays "active" after the
> start script exits, with `stop.sh` as the stop action — the start
> script backgrounds processes itself and then exits (there are two
> processes + the daemon now, not twelve services).

```ini
# /etc/systemd/system/parlay.service
[Unit]
Description=Parlay Telegram music bot
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
WorkingDirectory=/opt/parlay
User=parlay
ExecStart=/opt/parlay/start.sh
ExecStop=/opt/parlay/stop.sh
Restart=on-failure
RestartSec=10

[Install]
WantedBy=multi-user.target
```

```bash
sudo cp -r ParlayMusic /opt/parlay
sudo useradd -r -m -d /opt/parlay parlay 2>/dev/null || true
sudo chown -R parlay:parlay /opt/parlay
sudo systemctl daemon-reload
sudo systemctl enable --now parlay
systemctl status parlay
```

Notes:

- `Restart=on-failure` here only retries a *failed start* (a oneshot
  unit has no running process to restart). If a process dies later,
  nothing restarts it automatically — restart the bot by hand and
  check the logs first.
- Run as a non-root user (`User=parlay`); the install dir must be
  writable by that user (`data/`, `logs/`, downloads).
- If you would rather have systemd supervise the core in the
  foreground instead, run `services/core-cpp/build/parlay-core`
  directly with `Type=simple` in a *separate* unit — but then it
  does not start the backend, so do not mix the two approaches in
  one unit.

## Updating

1. `./stop.sh`.
2. Back up `data/` first (bbolt store, state.json, TDLib sessions, ML state).
3. `git pull`, `./install.sh`, `./build.sh`.
4. `./start.sh`.

Your `.env` and `parlay.toml` are preserved — they live outside the
build dirs. `data/` (state, queues, downloads) is also untouched by
an upgrade. If a release changes the config template, diff
`.env.example` / `parlay.toml.example` against your files and add
any new variables by hand.

## Troubleshooting

**Bot token invalid / `getMe` fails.**
Check the token first, without the bot running:

```bash
curl -s "https://api.telegram.org/bot<BOT_TOKEN>/getMe"
```

`{"ok":false,... "error_code":401}` means the token is wrong or
revoked — get a fresh one from @BotFather and put it in `.env` as
`BOT_TOKEN`. `{"ok":true,...}` means the token is fine and the problem
is elsewhere (proxy/firewall blocking `api.telegram.org`, or the core
reading a stale `.env` — restart after every `.env` edit). If the VPS
needs an HTTP proxy for outbound traffic, the core honours the
standard `https_proxy`/`HTTPS_PROXY` environment variables.

**UDS socket already in use / backend won't start.**
The backend creates `data/parlay-backend.sock` at startup. If a
stale backend is still running (or a previous one died without
removing the socket), the new backend fails to listen. Kill any
stale `parlay-backend` process first; the socket file itself is
removed and recreated on a clean start. The legacy core `:8080`
HTTP port can also clash — see "Port already in use" below.

**Port already in use.**
TCP listeners are core `127.0.0.1:8080`, backend gateway
`127.0.0.1:8081`, slskd 5030 (opt-in).
A failed bind shows in the owning process's log
("address already in use"). Find the squatter with
`ss -tlnp | grep 8080` and stop it. There are no per-service ports
to change anymore — core↔backend traffic is the UDS socket above.

**Voice chat never joins / `[voice] backend=unavailable`.**
Live voice needs all three, and the core logs exactly which one is
missing at startup:

1. An **assistant session**: `API_ID`/`API_HASH` (or `TD_API_ID`/
   `TD_API_HASH`) plus a pre-authorized session dir
   (`data/tdlib`, or `TD_SESSION_DIR`), or first-auth via
   `TD_PHONE`+`TD_CODE` (or `TD_QR=1` for QR login).
   The bot token alone cannot join a voice chat.
2. **Build-time linked libraries**: TDLib 1.8.72 is linked into the
   core at build time and ntgcalls into the backend via cgo — there
   are no `NTGCALLS_LIB` / `TDJSON_LIB` runtime env vars anymore.
   If the build could not find them, the binaries fail at build
   time, not at runtime; a missing `libtdjson.so.1.8.72` is a build
   problem (see `services/core-cpp/CMakeLists.txt`, `-DTDJSON_LIB=`).
3. An **open network**: direct TCP to Telegram DCs plus working
   UDP/RTP. Sandboxes and locked-down VPS firewalls block this —
   the sandbox this release was built in cannot do it at all, so a
   failed join there proves nothing about your host. If UDP is
   blocked, voice cannot work no matter what the config says.

**`/play` works but there is no audio.**
Same causes as above — the backend resolved the track but no voice
backend is attached. Check the core's log for the `[voice]` line.

**slskd fails / Soulseek downloads never start.**
slskd needs a **Soulseek account** (username + password) — set them in
slskd's own config/web UI on first run (`http://<host>:5030`). Without
a login slskd runs but cannot search or download, and the backend
fails those requests honestly. Also note Soulseek search is paced
(`SLSKD_SEARCH_MIN_INTERVAL_SECS`, default 10 s) — flooding it gets
the account throttled by the network.

**`PARLAY_TOKEN` missing at startup.**
The private core HTTP routes are disabled unless `PARLAY_TOKEN` is
configured. Set the same value for core and backend when using the
gateway-to-core chat bridge. The optional local operator API has its
own separate `PARLAY_LEGACY_API_TOKEN`; never reuse either token.

**A process exits immediately.**
Read its log — the usual causes are a missing env var (named in the
log), a stale UDS socket (above), or a missing tool (`ffmpeg` for
the voice pipeline, `yt-dlp` in `scripts/yt-dlp-venv` for the
daemon).

**Still stuck?**
Attach the last 50 lines of the failing process's log (redact any
token first) when asking for help. Never paste your `.env`.

# Step 9 E2E — credential-free proof + the phone test that remains

Date: 2026-12-09 (night IST). Branch `unify/parlay-ml-rich` @
`84b1db4`, fixes on `unify/e2e`. Host: the VPS, Docker Compose
project `parlay-unify-e2e`, loopback ports 18080/18081 only,
fresh archive of the branch (no `.git`, no `phase4/`/`refs/`
deps — the Dockerfiles fetched/built them), dummy
`BOT_TOKEN`/`API_ID`/`API_HASH` (no real credential anywhere),
`PARLAY_ML_DISCOVERY=0`. Nothing else on the VPS was touched;
containers/volumes created for this run were removed after.

This is DESIGN-UNIFY §10 split honestly: everything provable
without user credentials/sessions is proven below with
evidence; the rest is one consolidated phone test (§4) that
only the user can run.

## 1. Fresh-clone Docker build

`docker compose config` valid. Images built from the fresh
archive: `backend-go` (miniapp stage + ntgcalls + parlay-dsp +
Go), `core-cpp` (TDLib 1.8.69 fetch/build + core), `ml-python`,
`bgutil` pulled (`brainicism/bgutil-ytdlp-pot-provider:2.0.2-node`).

Five fresh-clone breaks found and fixed on `unify/e2e`:

1. **ntgcalls stage CMake too old.** `gcc:13-bookworm` ships
   CMake 3.25; ntgcalls 3.0.5 requires ≥3.27 — configure died
   after all downloads. Fix: pinned pip CMake 3.31.6 in that
   stage only, plus `scripts/fetch-deps.sh` now fails up front
   with the fix instead of after downloading.
2. **Backend link missing zlib.** `golang:1.26-bookworm` has no
   `zlib1g-dev`; cgo link died `cannot find -lz`. Fix: install
   it in the build stage, `zlib1g` explicit in runtime.
3. **PO-token mweb leg dead + download client forcing.**
   See §2.3.
4. **Core build OOM-thrash on 8 GB.** `cmake --build --parallel`
   (unbounded) recompiles dispatcher/rich TUs per test target;
   4× `-O3` cc1plus filled RAM+swap on the VPS. Fix:
   `--parallel 2` in `services/core-cpp/Dockerfile`.
5. **Core runtime libstdc++ too old.** gcc:13 build needs
   GLIBCXX_3.4.32; bookworm runtime stops at 3.4.30 — core
   died at exec. Fix: carry the build stage's
   `libstdc++.so.6.0.32` in `/usr/local/lib`.

Also: `scripts/check-td-schema.py` still hunted for the deleted
`tdButton` and warned "drift check skipped" forever. It now
checks the real emitter (`inlineKeyboardButtonJson`) and fails
if `@type`/`style`/`icon_custom_emoji_id` disappear.

## 2. Boot + IPC/HTTP proofs (backend-go + ml-python + bgutil)

Boot logs: yt-dlp daemon warm (2026.12.06), ntgcalls 3.0.5,
parlay-dsp linked, listen-room gateway enabled, HTTP on
8081, UDS listening. `ldd` on backend + both `.so`: no missing
libs. Sockets `parlay-backend.sock` (0600) and
`parlay-ml.sock` up; all three containers healthy.

### 2.1 IPC (length-prefixed JSON over the backend UDS, as core)

- `ping` → `{service: backend-go, version: 0.1.0}`.
- `po.status` → sidecar reachable at `http://bgutil:4416`.
- `livevoice.status` (no Gemini env) → `configured:false`,
  state idle, model/voice/persona named — refuses honestly,
  no fake session.
- `search.query "rick astley never gonna give you up"` → real
  YouTube results (ANDROID search, ~0.5 s).
- `membership.event`/`membership.list` roundtrip (audit seq 1);
  `activity.update`/`activity.get` roundtrip with honest
  `unknown` states (no assistant session feeding it yet).
- Unknown/unauthenticated shapes answer contract errors, not
  crashes (see compass below).

### 2.2 ML + Compass + outbox

- **Outbox drain:** with ml-python down, `ml.feedback` →
  `{status: queued}`, `ml.status` outbox_depth 1. After
  ml-python booted, depth drained to 0 and stayed 0.
- `ml.status` → connected, pipeline true, catalog counts,
  scheduler jobs, registry null (cold — honest).
- `ml.recommend` cold → `items: []` (no catalog, discovery
  off). After a room `queue_add` interaction landed
  (catalog_songs 0→1 via the interaction outbox),
  `ml.recommend` returned the track with callback token,
  score, drivers and `why_text`; `/api/ml/picks` served the
  same pick.
- `ml.feedback` direct → recorded; same `event_id` again →
  `duplicate` (dedup works). `ml.prefs get` roundtrip.
- Compass: `compass.consent` → `compass.prefs on` (private
  only — group attempt rejected with the exact instruction)
  → `compass.status` enabled. `compass.event` play accepted;
  gateway `GET /api/compass` returned a cold-start pick with
  minted +/- tokens. Feedback without exposure is rejected
  ("feedback requires an actual recommendation exposure").
- **Bug found+fixed:** a room `queue_add` click consumed the
  exposure's feedback slot, so the later +/- verdict answered
  `accepted:false`. Clicks now bind without burning the slot
  (`compass/store.py` + regression test); direct feedback
  after the fix → `accepted:true`.
- Python suites in the ml image: compass unittest **14 OK**
  (13 + the new regression), ml pytest **8 passed**,
  yt-dlp worker tests **5 PASS**.

### 2.3 PO-token (real resolves, `scripts/verify-po-token.sh`)

First run FAILED honestly: mint OK, ANDROID_VR + token OK
(206, 64 KiB), but the yt-dlp **mweb** leg returned
storyboard-only formats, token or not — and
`download.youtube` died the same way in production code.
Diagnosis on the VPS: forced `android_vr` extracts format 251
with `android_vr.player+<token>` (tokenless: no 251/140 at
all) but its stream URL 403s past ~1 MiB; yt-dlp's default
cookieless clients (visionos HLS) download the full file.
Fix: token prefix `mweb.player+` → `android_vr.player+`
everywhere, extract pins android_vr, downloads pin no client,
verify script's second leg is yt-dlp android_vr.

Re-run: **PASS** — mint 124 chars; ANDROID_VR + poToken 206;
yt-dlp android_vr + token format 251, 206. Baselines:
native tokenless also works on this IP (not isolated there);
yt-dlp tokenless has no audio format (token is what makes it
appear). `download.youtube` then produced a real
**7,045,581-byte mp3**. `po.status` acceptance is now
`verified_vps_2026-12-09` (docs/PO-TOKEN.md updated).

### 2.4 Mini App gateway + legacy surface

- `GET /` → 200, the built bundle (title Parlay).
- Forged initData → **401** `invalid_init_data`; garbage →
  401; no bearer → 401.
- initData signed with the dummy token (same HMAC Telegram
  uses) → 200 session. Two such users: create room, second
  joins, `queue_add` a YouTube URL → snapshot `playing` with
  the real track on both users, WS ticket issued. This is
  the rooms flow minus real Telegram launch + phone UI.
- `/api/ml/picks` with ML down → **502 engine_unavailable**
  (never faked empty); ML up → 200 with the real pick.
  `/api/compass` likewise 502 → 200.
- Legacy `/api/v1`: from another container on the compose
  network → **403**; via the published host port → **403**
  (docker NAT peer is not loopback); true loopback inside
  the container → 200 healthz, 404 honest now-playing.
  A public reverse proxy must still block `/api/v1`
  explicitly (INSTALL.md) — same-host proxy peers ARE
  loopback.

### 2.5 Restart resilience (backend + ml, same volume)

`docker compose restart ml-python backend-go`: both healthy,
catalog/compass consent+prefs/room persisted, room snapshot
idle (track had ended; no silent replay), replayed room
`action_id` → 409 `action_id_reused` (idempotency survived),
ML recommend still served the pick, PO sidecar still
reachable (token re-mints on demand; counters are
per-process by design).

### 2.6 Rich schema

`scripts/check-td-schema.py`: 3364 constructors, 92/92
emitter `@type`s present, expandable-quote `text` shape,
inlineButton text/style/type, inlineKeyboardButton
@type/style/icon — **OK, 0 warnings**. (`rich_test` was
already green on the VPS in step 1/triage; the core image
build compiles the C++ test targets too.)

### 2.7 Core with a dummy token

Core image built (TDLib layer 232, version 1.8.69 in its own
log). Booted against the healthy backend with the dummy
token/API id: HTTP API started, dual TDLib clients created,
bot auth reached a real Telegram DC and failed honestly —
`parlay-core: could not authorize the bot session: TDLib auth
request failed: API_ID_INVALID` — then exited 1 (no fake
online state, no crash loop inside the process). With real
`BOT_TOKEN`+`API_ID`/`API_HASH` this is the exact point the
phone test (§4) takes over.

## 3. What is NOT proven (blocked on the user)

No real bot token, assistant session, group VC, Gemini
credential, or phone was available, so none of these are
claimed: audible VC playback from any source; rich cards
rendering in a real client (badges, colored buttons,
tables, collapsibles, fallback); Mini App inside Telegram
(2D player, 3D view, WS sync on phones); Gemini Live audio
either transport; ML/Compass push DM + button taps;
membership/activity from real join/leave; mid-queue restart
with a live call. The dummy-token core boot (§2.7) proves
only honest auth failure, not Telegram behaviour.

## 4. The consolidated phone test (user, one sitting)

Setup first (§5 env), stack up, bot + assistant in one test
group with a voice chat, second account/phone for rooms.
Judge each line pass/fail; screenshot failures with the
card visible.

**Music + rich (steps 1/2):**
1. `/start`, `/help` — rich cards, headings/collapsibles,
   colored buttons, no plain-text fallback look.
2. `/play <youtube song>` — assistant joins VC, audible,
   now-playing rich card edits in place, progress moves,
   Primary/Success/Danger buttons work (pause/resume/skip).
3. Queue two more; `/queue` table renders; skip/seek/loop/
   shuffle/volume (panel)/FX each once; `/stop` leaves clean.
4. One track each: Spotify link, NetEase (`ne:` search or
   link), Lemonic/JioSaavn, Soulseek (if slskd configured),
   replied-to audio file. Note which resolve and which
   answer honestly unavailable.
5. `/search`, `/lyrics`, `/settings`, `/status` (PO-token
   row: sidecar up, token age), `/ping` — rich sweep, no
   plain replies, badges only where they fit.

**Rooms + Mini App (step 4):**
6. `/room` in group → Open room button → Mini App opens
   inside Telegram, 2D liquid-glass player primary.
7. Second user opens the same room: presence both ways,
   queue_add from phone B, play/pause/seek syncs on both
   phones within ~1 s, 3D view opens on click and returns.
8. Kill/reopen the Mini App mid-track: state resyncs, no
   duplicate queue entries.

**Gemini Live (step 3):**
9. Music playing → `/live join`: music pauses, speak Hindi,
   AI answers audibly; `/live status` card names transport/
   model/voice/speaker; speaker name matches who spoke.
10. `/live persona` pick another voice + `/tem` pick;
    applies next join. `/live transport token`, rejoin,
    speak; `/live transport apikey`, rejoin, speak. Both
    legs must answer; note lag difference.
11. `/play` while AI engaged preempts to music; `/stop`
    hands back to AI; `/live stop` resumes paused music,
    call stays joined; leave VC cleanly.

**ML + Compass (steps 5/6):**
12. DM `/start`, `/compass on`, `/compass suggestions` —
    rich card with -/+ buttons; tap + on one, - on another;
    second tap on same button does not double-count.
13. Play/skip/like 3-4 tracks in VC, then `/mood` (or
    `/recs`): picks arrive as rich card, +/- works, `/why`
    explains the last pick; `/never`, `/anchor`,
    `/adventurous`, `/digest`, `/journal` each answer.
14. Wait for / trigger the hourly push: exactly ONE
    recommendation DM (Compass and ML must not double-push).

**Membership/activity + restart:**
15. Second account joins/leaves the group and the VC:
    owner audit card + `/status` activity reflect it.
16. Mid-queue (2+ tracks queued, one playing): restart the
    stack. State recovered, no silent replay of the finished
    track, queue intact, `/play` works again, ML scheduler
    resumes, PO-token re-mints (`/status` row).

## 5. Env the user must supply (names only)

Required to boot real: `BOT_TOKEN`, `API_ID`, `API_HASH`
(or `TD_API_ID`/`TD_API_HASH`), `OWNER_ID`. Assistant
session: first login via `scripts/tdlib_login.py`
(`TD_PHONE`/`TD_CODE`/`TD_PASSWORD`/`TD_QR` as applicable)
into `data/tdlib` — never paste session strings in chat.

Mini App public: `PARLAY_MINI_APP_URL`,
`PARLAY_BOT_USERNAME` (or `TELEGRAM_BOT_USERNAME`),
`PARLAY_ALLOWED_ORIGINS` if not same-origin; HTTPS reverse
proxy in front of 127.0.0.1:8081 that blocks `/api/v1`.

Gemini Live (either leg; both for the full test):
`GEMINI_LIVE_TOKEN_URL` (+ optional
`GEMINI_LIVE_TOKEN_WARMUP_URL`, `GEMINI_LIVE_TOKEN_REFERER`,
`GEMINI_LIVE_TOKEN_USER_AGENT`, `GEMINI_LIVE_TOKEN_TTL`),
`GEMINI_API_KEY` or `GOOGLE_API_KEY`, optional
`GEMINI_LIVE_MODEL`, `GEMINI_LIVE_TRANSPORT`.

Per-source (only what he wants tested): `SPOTIFY_CLIENT_ID`,
`SPOTIFY_CLIENT_SECRET`, `SPOTIFY_REDIRECT_URI`;
`SLSKD_SLSK_USERNAME`, `SLSKD_SLSK_PASSWORD` (+ profile
`full`); `NETEASE_MUSIC_U`; `DEEZER_ARL`;
`LEMONIC_API_KEY`; `NAVIDROME_URL`, `NAVIDROME_USER`,
`NAVIDROME_PASSWORD`; `YOUTUBE_API_KEY` (Compass chart
discovery); `AUDD_API_TOKEN`; `GENIUS_ACCESS_TOKEN` /
`MUSIXMATCH_API_KEY`; `YTDLP_COOKIEFILE` (age-gated only).

Optional identity/UI: `SUDO_IDS`, `LOGGER_ID`,
`ASSISTANT_IDS`, `SUPPORT_CHAT`, `START_IMG`, `PING_IMG`,
`PARLAY_UPDATES_URL`, `PARLAY_SUPPORT_URL`,
`PARLAY_SOURCE_URL`, `PARLAY_TOKEN`, `PARLAY_OWNER_ID`.
Everything else has working defaults (.env.example).

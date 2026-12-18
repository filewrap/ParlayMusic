# Room mechanism audit B — music-bot + YukkiMusic (2026-12-14)

Scope: room mechanism ONLY. No fixing. Read-only clones: existing refs under
`~/workspace/parlay-unify-check/deep-audit-2026-12-14/refs/{YukkiMusic,music-bot}`
were found; fresh shallow clones to `/tmp/roomB/{yukki,music-bot}` confirmed identical HEADs,
and all line numbers below are from those trees (paths relative to each repo root).

- **YukkiMusic** — https://github.com/TheTeamVivek/YukkiMusic @ `6a876a8` (2026-11-07)
- **music-bot** — https://github.com/eeegoloauq/music-bot @ `5d2a73e` (2026-12-08)

## Headline

| | YukkiMusic | music-bot |
|---|---|---|
| Room exists? | Yes, but only as an internal per-chat VC playback object. No room UI, name, code, invite, or member list. | **No room mechanism at all.** Zero hits for `room`, `mini app/webapp`, `voice chat`, `group call`, `webrtc`, `websocket` in `src/`, `docs/`, `README.md`, `pyproject.toml`. It is a private Navidrome library manager/downloader (`README.md:1-11`, `pyproject.toml:5`). |
| MiniApp | None (no `web_app`/WebApp anywhere in Go code). | None. Only web surface is a token-gated upload page (below). |
| Frontend | Telegram chat only: rich messages + inline keyboards. | Telegram chat + inline mode; one static HTML upload page. |
| Queue sync | Single in-memory queue per chat; chat messages are snapshots, one now-playing message is re-edited every 4s. | No playback queue. Closest analogue: serialized download queue (semaphore 1) + per-run status messages. |

---

## 1. YukkiMusic

### 1.1 What a "room" is
- Process-wide in-memory registry `Rooms`, `map[int64]*Room` keyed by chat ID:
  `internal/core/room.go:40-47`. Not persisted (Mongo holds settings/auth/assistant
  assignment only; room/queue die on restart — registry is a plain map, `room.go:50-52`).
- `Room` fields: `ChatID` (identity = playback target), `ControlChatID` (UI chat; differs
  only in channel-play), `Assistant`, current `track`, `filePath`, `speed`, `loop`,
  `queue`, position `offset/anchor`, `autoplay`, `statusMsg` (`room.go:106-133`).
  **No participants, host/owner, title, password, invite code, or created-by.**
- Playback state (playing/paused/muted, position) is not stored: read back live from
  ntgcalls + anchor arithmetic (`room.go:104-105,157-207`).

### 1.2 Creation
- Implicit only. No `/room`, create command, or button (command table
  `internal/modules/handlers.go:36-114` has none). Sole creation call site:
  `getEffectiveRoom()` → `Rooms.GetOrCreate(chatID, ass)` (`internal/modules/helpers.go:167-190`),
  reached from `/play` family (`internal/modules/play.go:254-255`), `/queue`, `/stop`, etc.
  So even `/queue` or `/stop` on a fresh chat creates an empty room object first.
- Preconditions for `/play`: supergroup only (private/basic group/channel rejected,
  `play.go:200-203`, `helpers.go:72-88`); an assistant assigned to the chat
  (`internal/core/assistant.go:138-150`, index from DB); a voice chat must **already be
  running** — bot cannot start one: `VoiceInactive` → "No Active Voice Chat… start a voice
  chat first" (`play.go:320-322`, `internal/locales/en.yml:272-277`).
- Channel-play variant: room keyed by linked channel ID, controls rendered in origin
  group (`helpers.go:170-189`, `room.go:112-119`); setup via `/channelplay`
  (`handlers.go:89`, help `play.go:116-145`).

### 1.3 Join
- **Users** join by joining the Telegram voice chat themselves; the bot tracks no
  membership and sends no join UI. There is no room link/deep-link to share.
- **Assistant** (userbot) joins the *chat* (not just VC) on first play if absent:
  presence check → banned/inactive-VC/already-joined short-circuits → `cs.Join()` + 1s sleep
  (`play.go:305-334`). Join = invite-link `JoinChannel`, with join-request auto-approve by
  the bot, flood-wait handling and assistant switching (`internal/core/chat_state.go:252-373`).
  Presence/VC state cached and kept current by member/service-message updates
  (`chat_state.go:58-83,166-198`; `internal/modules/actions.go:35-50,84-110,163-218`).
- Actual stream start is ntgcalls `Play(chatID, ffmpeg pipeline)` guarded by
  room-still-registered check (`internal/core/media.go:253-279`); if something is already
  playing and not force, the track is queued instead (`media.go:53-62`).

### 1.4 What is shown (frontend/design)
All in-chat, HTML rich messages (gotdbot/TDLib rich format) + inline keyboards; locales
en/hi/ar/tr (`internal/locales/*.yml`), custom-emoji placeholders, optional coloured buttons.
- Flow: "Searching for: X" status message (`play.go:269-274`, `en.yml:587-588`) →
  "Downloading…" for tracks >600s with Cancel button (`play.go:447-455`) → edited in place
  into the now-playing card (`play.go:413-432`).
- Now-playing card: artwork photo (unless thumbnails disabled) or text; title link
  (truncated 25 chars), duration, requester mention (`helpers.go:217-227,232-315`,
  `en.yml:747-752`). Buttons: progress bar row (position + bar + duration, inert callback),
  `II/▷` pause-resume, `⟳` replay, `‣‣I` skip, `▢` stop, Close row
  (`internal/core/buttons.go:179-219`). Queued-single card: same controls minus progress,
  "Added to Queue: #N" (`play.go:572-590`, `en.yml:464-469`); multi-add: count header +
  "Use /queue" hint (`play.go:434-445`).
- `/queue`: rich card — now-playing aside (title/duration/requester), bordered striped
  table of up-next (15 first page, "Show N more" reveals all), per-row red `⨯` delete
  button (`internal/modules/queue.go:67-92,112-189`). Empty/inactive: plain warning text.
- VC lifecycle announcements in group: "Voice chat started! Use /play…", "Video chat
  ended, duration…", "Queue Finished!" (`actions.go:94-100`, `en.yml:735,784-785`).
- `/active` (sudo only): rich table of all live rooms — chat ID, status, track, queue size
  (`internal/modules/active.go:52-110`). This is the only cross-room view; no public room list.

### 1.5 New-user view
- Private `/start`: rich card (optional start image figure, pitch text) + buttons
  Add-me-to-group (`?startgroup&admin=invite_users`), Help, Updates, Support, Language,
  Source (`internal/modules/start.go:32-83`, `buttons.go:225-238`, `en.yml:720-724`).
  No room entry point — onboarding is "add bot to a group".
- Group `/start`: short rich pitch + support buttons (`start.go:36-46`, `en.yml:726-732`).
- Bot added to group: one line "Thanks for adding me! Use /play [song]…"
  (`actions.go:52-73`, `en.yml:71`). A user newly joining the group gets **nothing**
  (no welcome handler; member-add only reacts if the bot itself was added).
- First `/play` in a group with no VC: error card telling them to start a VC first
  (above). Nothing explains the assistant-join step until it fails (banned-assistant
  error names the assistant + ID, `play.go:314-319`).

### 1.6 Backend stack
Go 1.27 single binary (`go.mod:1-13`): gotdbot (TDLib) for the bot client
(`internal/core/clients.go:28,70-93`), gogram userbot assistants with multi-format
session-string import (`internal/core/assistant.go:31,54-150`), ntgcalls via cgo for VC
streaming (`cmd/app/main.go:19-34`, `ntgcalls/`), ffmpeg pipelines for audio/video+speed
(`media.go:281-448`), MongoDB for settings/auth/sudo/served stats (`cmd/app/main.go:73-84`,
`internal/database/`). HTTP server exists but serves only `net/http/pprof` on `config.Port`
— no routes, no API (`cmd/app/main.go:41-43,105-117`). No websocket/SSE anywhere.

### 1.7 Close / leave
- `/stop`|`/end` (admin/auth): if paused/muted, first asks with Resume/Unmute + red Stop
  confirm buttons (4s suggestion cooldown); else `Rooms.Delete` + "Playback stopped and
  cleared by {user}" (`internal/modules/stop.go:52-116`, `buttons.go:160-177`).
- `Delete` = remove from registry + cleanup cached file + `Ntg.Stop(chatID)`
  (`room.go:81-95`, `media.go:165-177`). **Assistant does not leave the VC or the chat**
  on stop/queue-end — it stays a member, idle.
- Queue drained on stream-end (after autoplay attempt): room deleted, "Queue Finished!"
  (`internal/modules/call.go:32-65`). Download/play failure on advance also deletes room
  (`call.go:92-115`). Skip-to-empty, callback stop, GROUPCALL_INVALID/timeout/RTMP errors
  likewise (`internal/modules/callback.go:339-410`, `play.go:493-520`).
- VC ended by users: room deleted after 500ms (`actions.go:102-110`). Assistant banned:
  room deleted + unban attempt/warning (`actions.go:234-252`). Bot removed/demoted
  (if `LeaveOnDemoted`): room + chat state dropped, bot leaves (`actions.go:163-232,254-258`).
- Assistant chat-leaving is only the periodic autoleave: every 10 min, leaves chats with
  no active room, ≤50 per sweep, 3s apart, toggleable (`internal/modules/autoleave.go:36-38,128-206`).
- Close button on now-playing card only deletes that message — playback/room untouched,
  and **anyone** can tap it (no auth check, `callback.go:52-56`).

### 1.8 Permissions
- Play: everyone by default; optional play-mode restricts `/play` to admins+auth users
  (`play.go:239-252`). Note: `/fplay` help claims admin/auth-only (`play.go:76-98`) but
  `allow()` has no Force branch — force-play is gated only by play-mode. (Observation, not fixed.)
- Controls (pause/resume/skip/stop/replay/mute buttons, `/queue` delete/move/clear,
  download cancel): admin-or-auth per chat, with admin-mode setting
  `admin` / `adminauth` (default) / `everyone`; owner/sudo always pass
  (`helpers.go:90-165`, `internal/database/admin_mode.go:20-38`, `callback.go:89-91,125-160,223-235`).
  Callback payload carries raw room chat ID (`room:<chatID>:<action>`, `buttons.go:179-182`),
  auth is checked against the chat the button was tapped in (`callback.go:63-91`).
- Ungated: viewing `/queue` (non-channel), queue "show more", progress button, Close button
  (`queue.go:67-92`, `callback.go:52-61,191-221`).
- Global: blacklist (user/chat) + maintenance wrappers on every handler
  (`helpers.go:392-430`, `handlers.go:116-147`); sudo/owner for `/active`, broadcast, etc.

### 1.9 Queue sync
- One authoritative in-memory queue per room, mutex-guarded; snapshot copies out
  (`internal/core/queue.go:27-184`: push/remove/removeByID/move/clear/pop with
  shuffle-random pop and loop consumption in `NextTrack`).
- Admission rules: single non-force duplicate rejected (incl. currently playing),
  duration limit, queue limit trimming, `QueueLimit=0`+active rejects
  (`play.go:341-386,530-538`).
- Sync to clients is message-edit only, no push channel:
  - Now-playing message re-edited every 4s (≤20 rooms concurrently) to refresh progress —
    skipped while paused (`internal/modules/monitor.go:27-72`, started `handlers.go:153`).
  - Queue cards are static snapshots; only the card where delete/show-more was tapped is
    re-rendered (`callback.go:176-221`). Other members' queue cards go stale silently.
  - Track advance posts a fresh "Downloading next…" → now-playing message and rebinds
    `statusMsg` (`call.go:67-118`); the old card is not edited/deleted there.
  - Button spam: 3s per-user-per-chat flood cooldown on room callbacks (`callback.go:93-104`).

### 1.10 MiniApp
None. No WebApp button, no web frontend, no room API; the only HTTP listener is pprof
(`cmd/app/main.go:105-117`).

---

## 2. music-bot (eeegoloauq)

### 2.1 Room / creation / join
- No room, VC, or shared-listening concept exists to create or join. The shared thing is
  one Navidrome library on disk (`MUSIC_DIR`, `src/config.py:18`) managed by a private bot.
- "Joining" = being added to `ALLOWED_USERS` env list by the operator (`src/config.py:16-18`).
  Multi-user separation is an unimplemented design note: "Status: design note, awaiting
  sign-off. No code written yet" — today a second allowed user shares the owner's library,
  inline search and `/file` root (`docs/multi-user.md:1-16`). Proposed `/invite` one-time
  code + per-user Navidrome provisioning is design only (`docs/multi-user.md:52-72`).

### 2.2 What is shown / new-user view
- Unauthorized `/start`: "This is a private bot… Your user ID: … add this ID to
  ALLOWED_USERS" + GitHub link (`src/flows/handlers.py:40-55`). That is the entire
  new-user experience; all other commands silently ignore non-allowed users
  (`src/flows/common.py:236-244`).
- Allowed `/start`: one line (paste a link / inline / /help) + pinned shortcut keyboard —
  two rows of inline-mode switch buttons (Search/Library/Delete, Playing/Lyrics/Share),
  plus Upload-page button if configured (`handlers.py:56-105`). `/help` is a plain
  HTML command list (`handlers.py:108-132`). No rich messages, no artwork cards in chat.
- Closest "now playing" surface: inline `np` shares the track currently playing in
  **Navidrome** (someone's own client playback) as audio into any chat; `s` share link,
  `l` lyrics (`src/inline.py:649-765`, `src/navidrome.py:84`, `README.md:24-33`).
  Read-only snapshot, no controls, no sync.

### 2.3 Frontend stack/design
- Telegram Bot API via python-telegram-bot ≥21, inline keyboards + inline mode only
  (`pyproject.toml:8-13`, handler table `src/bot.py:147-182`).
- One web page: single-file static HTML/CSS/JS upload dropzone (system-ui, light/dark via
  `color-scheme`, dashed drop area, progress bar), served by aiohttp; token password field
  + Bearer auth, off unless `UPLOAD_HTTP_PORT` set (`src/upload_web.py:1-13,31-123,178-223`,
  `src/config.py:54-67`). It is an import intake, not a room/player; status feedback is
  explicitly "watch Telegram" (`upload_web.py:60,100`). Not a MiniApp (plain URL button,
  no Telegram WebApp JS/initData).

### 2.4 Backend stack
Python ≥3.12, asyncio, python-telegram-bot, aiohttp, mutagen, python-dotenv; optional
slskd-api for Soulseek (`pyproject.toml:5-16`). Navidrome via its HTTP/Subsonic API
(`src/navidrome.py`), library = shared filesystem dir also written by slskd/Samba
(`src/bot.py:203-214`). State: in-memory flow state + on-disk resume journal keyed by
(kind,id,chat_id) (`src/flows/state.py:1-33`, `docs/multi-user.md:9-11`). Docker compose
deployment (`compose.yaml`, `README.md:13-19`).

### 2.5 Close / leave
- Nothing to leave. Analogues: per-run ✖ Cancel button on download/import status
  messages — only the requesting chat may cancel, run does its own cleanup and writes
  final text (`src/flows/common.py:28-64,388-422`); duplicate request → "Already queued."
  (`src/flows/downloads.py:139,316,581`). Removing a user = operator edits
  `ALLOWED_USERS` and restarts (config read at import, `src/config.py:16-18`).

### 2.6 Permissions
- Single flat allowlist, no roles: every allowed user can download into, browse, retag
  and delete from the one shared library (`common.py:236-244`; inline checks
  `src/inline.py:544,714`; library actions `src/flows/library_actions.py:137,246,273`).
  One exception: upload-choice confirmation restricted to first allowed user in their
  own DM (`src/upload_choices.py:25-27`). Share-link creation is requester-bound
  (`src/inline.py:538-560`). Upload web page: shared Bearer token, constant-time compare,
  page itself public (`upload_web.py:178-197`).

### 2.7 Queue sync
- No playback queue. Download/import/retag/maintenance writes are globally serialized
  with `asyncio.Semaphore(1)` + in-flight dedupe set (`src/flows/state.py:10-15`);
  Soulseek search serialized behind one lock, so users queue behind each other
  (`src/soulseek/client.py:297,420`, noted in `docs/multi-user.md:34-36`).
- Visibility: each run edits its own status message in the requesting chat; `/status`
  shows count/kinds of active runs + provider/Navidrome health to any allowed user
  (`src/flows/handlers.py:193-227`). No cross-chat broadcast or shared queue view.

### 2.8 MiniApp
None. No WebApp button/initData anywhere; the upload page above is the only web surface.

---

## 3. Takeaways for a room design (evidence only)

1. Yukki's "room" = chat-ID-keyed in-memory playback state; creation/join are implicit
   side effects of `/play` + a pre-started Telegram VC. There is no room identity a user
   can see, share, or rejoin from elsewhere.
2. Neither repo has a MiniApp, room API, websocket, participant list, or host concept.
   Yukki's only HTTP server is pprof; music-bot's only web page is a token upload form.
3. Sync in Yukki is edit-one-message (4s progress poll) + static snapshot cards;
   queue views held by other members are never updated.
4. Close in Yukki stops the stream and forgets state but leaves the assistant in the
   chat; leaving the chat is a separate periodic autoleave sweep.
5. Permissions in Yukki are chat-role based (admin/auth/everyone modes) with a few
   ungated surfaces (queue view, show-more, Close-message). music-bot is a flat
   operator allowlist over one shared library, multi-tenancy explicitly unbuilt.

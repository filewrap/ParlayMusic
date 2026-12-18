# Room Mechanism Deep Audit — 2026-12-14

Repos: wavetune, ParvatiMusic, music-bot, YukkiMusic, ArcMusic, TinaMusic. Evidence file:line.

# Room mechanism audit — wavetune + ParvatiMusic (2026-12-14)

Scope: room mechanism ONLY. Read-only audit of existing clones, no code changed, nothing built/run.
Paths below are relative to `~/workspace/parlay-unify-check/deep-audit-2026-12-14/refs/`
(`wavetune/…`, `ParvatiMusic/…`). Every claim carries file:line evidence.

## Headline

- **wavetune has NO room mechanism at all** — no room, no listen-together, no socket/presence,
  no Telegram code, no auth, no shared queue. It is a single-user web music player.
  Its README claims the opposite (see §1.1) — README ≠ code.
- **ParvatiMusic's "room" is not a user-created room either**: a room = one Telegram group's
  playback state, keyed by `chat_id`, auto-created on first `/play` (or MiniApp queue-add),
  with the assistant account auto-joining the group and auto-opening/joining its voice chat.
  There is no room code/link/invite, no room list to join, no host role. The MiniApp is a
  full second surface (Song/Chat/Members/Queue/Profile) over the *same* in-memory room map.

---

## 1. wavetune (`4nuxd/wavetune`)

### 1.1 README claims vs code
- README: "Web-Based Telegram Music Bot… seamless integration with Telegram Mini Apps"
  (`wavetune/README.md:3`), features incl. playlist share, YouTube/Spotify/Apple, AI chat,
  live radio (`wavetune/README.md:11-21`), usage "/play command… Control music via the Web GUI
  (Accessible via Telegram Mini Apps)" (`wavetune/README.md:47-50`).
- Code: zero hits for `telegram|webapp|initdata|auth|login` across `app/ components/ lib/ hooks/`
  (grep, 2026-12-14); zero hits for `room|listen-together|party|socket|websocket|pusher|ably|
  liveblocks|presence|multiplayer` outside LICENSE boilerplate. Package name is still
  `"musichub"` (`wavetune/package.json:2`) — it is the MusicHub web player rebranded
  (credit: `wavetune/README.md:74-75`).

### 1.2 Room creation / join / close / leave
- None. No creation flow, no join flow, no invite/code/link, no leave/close. The only
  "share" is `navigator.share` of the song URL `https://<host>/<song-id>`
  (`wavetune/app/(player)/_components/Player.jsx:89-97`) — opening it starts that song
  solo in the other browser; nothing is synced.
- Closest to "leave": the mini-player close button clears local state
  (`values.setMusic(null); localStorage.clear(); … audioRef.current.src = null`,
  `wavetune/components/cards/player.jsx:129`).

### 1.3 What is shown / new-user view
- New user lands directly on discovery rails, no onboarding/login/room picker:
  Songs ("Top new released songs"), Albums, Artists, Trending, each a horizontal
  scroll row with skeleton cards while loading (`wavetune/app/(root)/page.js:37-63,65-89,91-145,147-171`),
  fed by `getSongs("latest")`, `getSongs("trending")`, `searchAlbumByQuery("latest")`
  on mount (`wavetune/app/(root)/page.js:31-35`).
- Routes are only: home, `album/[id]`, `search/[id]`, player `[id]`
  (file tree: `wavetune/app/(root)/…`, `wavetune/app/(player)/[id]/page.jsx`).
- Player page: artwork/title, seek slider, play/pause, prev/next, loop, download,
  share, suggestions ("next") — controls imported at
  `wavetune/app/(player)/_components/Player.jsx:3`, queue/next logic `:99-135`.
- Returning user: last song restored from `localStorage["last-played"]`
  (`wavetune/components/music-provider.jsx:61-65`).

### 1.4 Frontend stack / design
- Next.js 14.2 + React 18 (`wavetune/package.json:22,26-27`), Tailwind 3
  (`wavetune/package.json:41`), shadcn-style Radix primitives (dialog/dropdown/slider/
  scroll-area/tooltip, `wavetune/package.json:11-17`), lucide-react + react-icons
  (`wavetune/package.json:21,25`), next-themes, sonner toasts, next-pwa
  (`wavetune/package.json:23-24,29`). Plain JS/JSX, no TypeScript despite README:3.
- Design: Bricolage Grotesque font, system light/dark theme, top loading bar, toast
  top-center (`wavetune/app/layout.js:1-11,24-47`); card rails + fixed bottom mini-player
  (`wavetune/components/cards/player.jsx:109`). PWA manifest (`wavetune/app/layout.js:17`).

### 1.5 Backend stack
- No backend in repo: no API routes, no server code, no DB. All data is fetched
  client-side from an external API base `NEXT_PUBLIC_API_URL` (throws if unset)
  with 5 GET endpoints only: `search/songs`, `songs/<id>`, `songs/<id>/suggestions`,
  `search/albums`, `albums?id=` (`wavetune/lib/fetch.js:1-49`). Audio streams direct
  from the API's `downloadUrl` in a browser `<audio>` element
  (`wavetune/app/(player)/_components/Player.jsx:28-37`).

### 1.6 Permissions
- None — no identity at all. Everyone who opens the site has full control of their
  own local player; there is nothing shared to protect.

### 1.7 Queue sync
- Queue is per-browser React state: `const [queue, setQueue] = useState([])`
  (`wavetune/app/(player)/_components/Player.jsx:25`), filled only from API
  suggestions after a next-track jump (`:116-121`), consumed head-first (`:100-105`).
  Play state/position/last-played persist in `localStorage` keys `p`, `c`, `last-played`
  (`:50-53,139-148`). No cross-device, cross-user, or server sync of any kind.

### 1.8 MiniApp
- None. No Telegram WebApp script, no initData handling, no bot. It could be pointed
  at as a MiniApp URL, but it would behave identically to a plain browser tab and
  would not know the Telegram user or chat.

---

## 2. ParvatiMusic (`Iotatg/ParvatiMusic`)

### 2.1 What a "room" is
- Per-chat playback state machine: `RoomState { id, chat_id, status_msg, track,
  queue: Vec<Track>, playing, paused, muted, speed, position, loop_n, shuffle,
  autoplay, played_history, … }` (`ParvatiMusic/bot/src/room.rs:26-49`), header
  comment "per-chat playback state machine" (`room.rs:1-2`).
- Global in-memory map `chat_id -> Arc<Mutex<RoomState>>` (`room.rs:431-442`);
  `create_room` is idempotent — existing room returned as-is (`room.rs:458-465`).
  Rooms are NOT persisted; restart = no rooms (map is process state, `room.rs:429-442`).
- No room name/code/password/host/member-list inside RoomState — identity is the
  Telegram group itself (`id == chat_id`, `room.rs:60-62`). Channel play (`cplay`)
  re-keys the room to the linked channel id (`bot/src/modules/play.rs:191-205`).

### 2.2 Room creation
- Implicit, on first play: `/play` family → `play_room()` → `rooms.create_room(room_id,
  db::autoplay(room_id))` (`bot/src/modules/play.rs:191-205`), before query validation
  (empty query still leaves an empty room behind, `play.rs:224-251`).
- Also implicit from MiniApp: queue-add/play create the room if the chat never played
  (`bot/src/webapp.rs:2974-2979` `cmd_queue_add`, `webapp.rs:3228` in `start_track_async`).
- Voice chat itself is auto-created if nobody started one: assistant calls
  `ensure_group_call(chat_id, "🎵 Music Room")` (`bot/src/context.rs:260-264`), and if
  Telegram refuses with `CHAT_ADMIN_REQUIRED`, the bot promotes the assistant
  (manage-voice-chats right) and retries once (`context.rs:267-276`,
  `webapp.rs:5104-5127` `ensure_assistant_admin`).

### 2.3 Join
- Users join by joining the Telegram group + its voice chat — there is no room-join
  step, code, or approval inside the bot. Listening = being in the VC.
- The *assistant* (userbot session) joins the group automatically before queueing:
  membership check via bot (`bot/src/modules/chat_state.rs:78-104`); if absent, joins
  by public username, else by a fresh bot-created invite link (`chat_state.rs:106-129`);
  join-by-request chats: bot approves its own assistant's request (`chat_state.rs:136-144`);
  banned assistant / bot-not-admin produce user-facing errors (`chat_state.rs:81-101,166-174`).
- Assistant joins the call via ntgcalls WebRTC: sources configured → offer →
  `join_group_call` → connect → wait-connected 20s, any failure stops the binding
  (`bot/src/context.rs:214-312`, join at `:286`). Audio↔video switch forces re-join
  because the SDP offer is fixed at join (`context.rs:324-336`).
- MiniApp "join" = opening the app: verified Telegram identity + must be a member of
  the mirrored chat (see §2.9); the app follows the configured chat or the most
  recently active live room (`bot/src/webapp.rs:1124-1160` `active_chat`), and each
  viewer can switch between known groups independently (`webapp.rs:4769-4791`
  `/api/chat/select`, per-user `view_chat` map).

### 2.4 What is shown (bot surface)
- Now-playing card: artwork photo (unless thumbnails disabled) else text
  (`bot/src/modules/common.rs:167-185` `publish_card`); caption = title (25 chars),
  duration, requester (`common.rs:134-147`; locale `bot/locales/en.yml:1020-1024`).
  One live card per room: new card deletes the previous (`common.rs:187-199`).
- Card buttons: progress row `pos ▓▓░░ dur`, then ▶ resume / II pause / ⟳ replay /
  ‣‣I skip / ▢ stop, −15s/+15s seek, autoplay toggle with state, Close
  (`bot/src/buttons.rs:99-134`). Callback payloads are `room:{chat_id}:{action}`,
  base64-encoded (`buttons.rs:58-64,101-102`). Button colours are random
  red/blue/green per button unless disabled (`buttons.rs:30-46`).
- Queued reply: separate card without progress row, "incoming track #N, melody,
  length, requester, standby" (`common.rs:254-259`; `en.yml:602-608`); the live
  now-playing card is left untouched.
- `/queue`: header + now-playing (title — requester [duration]) + up-next, max 10
  shown, blockquote when ≥3, "…and N more" (`bot/src/modules/queuecmd.rs:51-92`).
- Transport presses edit the card in place with paused/muted/resumed text naming
  the presser (`bot/src/modules/roomcb.rs:117-149`).

### 2.5 New-user view
- DM `/start`: photo + welcome blockquote + Add-me (startgroup, `admin=invite_users`),
  Help, Updates, Support, Source buttons (`bot/src/modules/basic.rs:33-57`,
  `bot/src/buttons.rs:226-245`, text `en.yml:998`). No room creation/join CTA.
- Group `/start`: one-line "I'm here! try a command…" (`basic.rs:40`, `en.yml:1001`).
- `/help` in group redirects to DM help (`basic.rs:103-125`); help is a 12-topic
  button grid (`buttons.rs:190-216`). A new group member's first room contact is
  seeing someone else's now-playing card or typing `/play` themselves.
- MiniApp first open: Song tab (`miniapp/index.html:87,128`); if nothing playing,
  "NO SONG PLAYING — Search above or send /play in the bot" + Open-bot button
  (`index.html:129-135`); if session ended, "VOICE CHAT ENDED" + stats grid +
  "Start a new session" (`index.html:137-147`); unverified/non-member gets a
  full-screen verification block instead of the room (`miniapp/assets/js/app.js:345-366`,
  server 401 at `bot/src/webapp.rs:3307-3318`).

### 2.6 Frontend stack / design (MiniApp)
- Vanilla HTML/CSS/JS, no framework, no build step, no package.json in `miniapp/`:
  one `index.html` (697 lines), `assets/css/app.css` (2227), `assets/js/app.js` (4493),
  Telegram WebApp script (`miniapp/index.html:8,11`). Optional Node static/demo/proxy
  server for local dev (`miniapp/server.mjs:7-22,245-298`).
- Design: dark glassy editorial, black bg, Poppins + Space Mono, blue accent
  `#2f9bff`, safe-area aware (`miniapp/assets/css/app.css:1-44`); phone-frame stage
  with gradient border on desktop (`app.css:63-90`), blurred pill top bar with LIVE
  badge + room name + "N in room · M online" (`index.html:90-117`), artwork-backed
  blurred background (`index.html:84-85`), inline SVG icon sprite (`index.html:33-77`).
- 5 bottom tabs: Song / Chat / Members / Queue / Profile (`index.html:397-401`);
  views at `index.html:128` (song), `:212` (chat), `:282` (members), `:312` (queue),
  `:325` (profile). Song view: quote, artwork (img/video/audio element), requester
  avatar, seek bar, loop/play/next, Like + Sleep chips (`index.html:148-210`).
  Chat mirrors the real group (send/react/delete/stickers/DMs), Members shows roster
  with role tags + invite/search, Queue shows up-next with clear/reorder/remove,
  Profile shows stats/settings (routes in §2.9; design notes `docs/miniapp.md:83-95,97-140`).

### 2.7 Backend stack
- Rust workspace (edition 2024): `bot` + `mtproto` + `ntg` members, vendored ferogram
  (`ParvatiMusic/Cargo.toml:1-13`); bot deps: serde_json, reqwest (blocking, rustls),
  tokio, hmac+sha2 for initData (`ParvatiMusic/bot/Cargo.toml:8-24`).
- Messaging is MTProto bot-mode (own `parvati_mtproto`), voice is ntgcalls WebRTC via
  assistant user session (`bot/Cargo.toml:6`, `bot/src/context.rs:180-188`).
- MiniApp backend is hand-rolled HTTP on std `TcpListener` inside the bot process,
  default port 8080 (`bot/src/webapp.rs:656-660,736-750`), serving static files +
  JSON `/api/*` + SSE (`webapp.rs:3299-3334`). Same `Rooms` map as chat commands —
  "Telegram and the app never disagree" (`docs/miniapp.md:3-5`).
- Persistence: room/queue state memory-only (§2.1); chat mirror + registry + DMs +
  library cached as JSON files under `cache/` (`docs/miniapp.md:113-122`).

### 2.8 Permissions
- `/play`: everyone, unless per-chat admins-only play mode is on → then authorized/
  sudo only (`bot/src/modules/play.rs:216-222`; flag `bot/src/db.rs:103-106`).
  Queue limit + duration limit enforced (`play.rs:233-244`).
- Card buttons: owner / sudo / per-chat authorized only — a plain member pressing
  pause/skip/stop gets an alert (`bot/src/modules/roomcb.rs:44-63`, checked at
  `:198-203` before flood guard). "Authorized" = sudo list or per-chat auth set
  (`bot/src/db.rs:161-168`); note group admins are NOT automatically authorized by
  this check — they must be in the auth set (or owner/sudo).
- VC control commands (seek/loop/speed/shuffle/remove/clear/move/mute…): same
  owner/sudo/authorized gate (`bot/src/modules/vc.rs:103-124`, 14 call sites).
- **Inconsistency:** `/pause`, `/resume`, `/skip`, `/stop`, `/end` command handlers
  have NO auth check — any group member can run them (only private/channel refusal):
  `bot/src/modules/pause.rs:42-60`, `bot/src/modules/skip.rs:40-65`,
  `bot/src/modules/stop.rs:16-45`. So the card is stricter than the commands.
- `/queue` view: any member (`queuecmd.rs:16-49`). `/active` list: owner/sudo
  (`vc.rs:995-998`).
- MiniApp: any verified member can play/pause/seek/skip/queue-add/remove/move/clear
  — no admin check on transport/queue routes (`bot/src/webapp.rs:4186-4285`).
  Admin/owner-only: end session (`webapp.rs:4884-4902`), bot leave group
  (`webapp.rs:4697-4725`), clear/forget chat mirror (`webapp.rs:4726-4768`),
  promote/kick/ban members (`webapp.rs:4838-4871`).

### 2.9 MiniApp auth + sync (queue sync)
- Auth: every `/api/*` request verified — Telegram initData HMAC
  (`secret=HMAC("WebAppData", bot_token)`), fresh `auth_date` (default 24h),
  optional allow-list, membership of mirrored chat required by default
  (`bot/src/webapp.rs:984-1056` `authorize`, `:1058-1062` verify, `:1064-1122`
  `member_ok`; env defaults `webapp.rs:706-715`). Credential via header, `?init=`,
  or cookie (`webapp.rs:986-993`). Static-token and allow-open escape hatches exist
  (`webapp.rs:1032-1053`). Fail-open corners: empty roster or bridge error lets a
  verified user through (`webapp.rs:1080-1085,1106-1112`).
- Sync: SSE `/api/events` pushes full state snapshot on change + 5s playhead drift
  correction, 1s server loop, ping frames (`webapp.rs:1501-1555` broadcast,
  `:4952-4987` stream loop); client interpolates position locally each second
  (`miniapp/assets/js/app.js:351`) and falls back to polling `/api/state`
  (`app.js:4471-4490`). Frames are chat-tagged so a late frame can't paint the
  wrong group (`webapp.rs:1514-1518`).
- Queue ops are direct mutations of the shared `RoomState.queue` under its mutex:
  add (dedup by id; idle room starts the track immediately instead of queueing),
  remove by index, move from→to, clear (`webapp.rs:2974-3008,4217-4285`;
  `room.rs:214-243` remove/move/shuffle). Bot `/play` appends via `RoomState::play`
  when something is already playing (`room.rs:149-156`). Advance on stream-end:
  loop → queue head (random under shuffle) → autoplay pick → finished
  (`room.rs:181-208`, `bot/src/monitor.rs:57-83,121-145`); miniapp pending play
  defers monitor advance so the user's pick isn't interrupted (`monitor.rs:90-99`).
- Position is computed, not streamed: `position += elapsed × speed`, skipped when
  paused (`room.rs:269-283`).

### 2.10 Close / leave
- `/stop` = `/end` (aliases, + `cstop/cend` for linked channel)
  (`bot/src/modules/stop.rs:8-13`). Paused/muted room first gets a confirm card
  (Resume/Unmute vs Confirm-stop) instead of dying (`stop.rs:47-55`,
  `buttons.rs:136-148`). Healthy room: `end_session` → drop room + stop engine
  (assistant leaves call) + finish session stats (`stop.rs:57-66`,
  `webapp.rs:5078-5093,5129-5138`); fallback bare `drop_room` if MiniApp not
  installed. Card ▢ stop takes the same path (`roomcb.rs:448-465`).
- Card "Close" button only deletes the card message — playback continues
  (`roomcb.rs:96-99`, registered `:18`); no auth check on it.
- Queue finished (no autoplay): status card edited to "queue finished", room
  dropped (`monitor.rs:140-145,74-80`); download failures retry next tracks and
  stay in call idle rather than hanging up (`monitor.rs:147-160`).
- Errors drop the room: voice timeout, RTMP VC, GROUPCALL_INVALID
  (`play.rs:110-132`); skip-to-empty/failure paths drop it too (`roomcb.rs:380-456`).
- MiniApp: End session (admin/owner, §2.8) and bot-leave-group are separate
  actions; leaving hides the chat from the switcher but keeps the mirror on disk
  for re-invite (`webapp.rs:4697-4725`). Sleep timer stops playback server-side
  (`webapp.rs:4278-4284` + watcher thread `webapp.rs:751-764`)).
- User leaving the VC/group: no per-user room state to clean — room lives until
  stop/finish/error regardless of who is listening. (No listener-count-based
  auto-close found in room/monitor code.)

---

## 3. Side-by-side (room mechanism only)

| Aspect | wavetune | ParvatiMusic |
|---|---|---|
| Room exists | No | Yes = per-group playback state, `chat_id`-keyed (`room.rs:26,431`) |
| Creation | — | Implicit on first `/play`/MiniApp add; VC auto-created "🎵 Music Room" (`play.rs:204`, `context.rs:263`) |
| Join | — (share = song link, solo) | Join group + VC; assistant auto-joins group/call (`chat_state.rs:106-129`, `context.rs:286`) |
| Shown | Discovery rails, solo player | Now-playing card + transport buttons; MiniApp 5 tabs |
| New user | Straight to rails, no login | `/start` welcome + Add-me; MiniApp empty/ended/401 states |
| Frontend | Next14/React18/Tailwind/shadcn PWA | Vanilla HTML/CSS/JS MiniApp, dark glassy |
| Backend | None; external REST API, client fetch | Rust MTProto bot + ntgcalls + hand-rolled HTTP/SSE in-process |
| Close/leave | Close mini-player (local clear) | `/stop`/`/end`, card stop, queue-finish, error drops; card Close = delete msg only |
| Permissions | None (no identity) | Play: all (admins-only mode optional); card/VC cmds: owner/sudo/auth; pause/skip/stop cmds: ungated; MiniApp transport: any verified member, end/leave/mod: admin |
| Queue sync | Local `useState`+localStorage, suggestions only | Shared mutex queue; SSE snapshot + drift correction + poll fallback |
| MiniApp | None (README claim only) | Full: initData HMAC + membership, chat mirror, members, queue, profile |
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
# Room mechanism audit — ArcMusic + TinaMusic (2026-12-14)

Scope: room mechanism ONLY. No fixing. Read-only text audit of existing clones
under `~/workspace/parlay-unify-check/deep-audit-2026-12-14/refs/`:

- `A:` = `refs/ArcMusic` (tusar404/ArcMusic, master `d4f55baee3cccadb2756ca08e34f777276a4bb71`, read from `.git/refs/heads/master`)
- `T:` = `refs/TinaMusic` (SUDEEPBOTS/TinaMusic, main `4886805947a27926d092d390d5c6602b1c42b90e`, read from `.git/refs/heads/main`)

All evidence below is `file:line` inside those clones. Nothing was run, built, or tested live;
behaviour claims are from code reading only.

## Headline verdict

**Neither repo has a room in the Parlay sense** (a shareable web/MiniApp listening room with
its own frontend, join link, member list, and synced queue). In both, "room" is only the
internal name for **one in-memory playback session keyed by Telegram chat_id**, bound to that
group/channel's voice chat. There is no room creation command, no room code/link, no member
roster, no per-room page. A user "joins the room" only by being in the Telegram group and
its voice chat.

- ArcMusic: explicit `RoomState` type + `rooms map[int64]*RoomState`
  (`A:internal/core/room_state.go:23-30`), callback prefix `room:`/`croom:`
  (`A:internal/core/buttons.go:63-65,87-89`). No MiniApp/web frontend at all — grep for
  `miniapp|web_app|startapp` over the whole repo: zero hits. Its only HTTP server is a
  bare `http.ListenAndServe(addr, nil)` with no handlers (health/port-bind stub)
  (`A:cmd/app/main.go:85,90-98`).
- TinaMusic: no `Room` type at all; the word survives only in callback data
  `room:<chat_id>:<action>` (`T:src/bot_engine.cpp:238,1975`) and in **one hardcoded
  external MiniApp button**: `✨ ᴊσɪη ꝛσσϻ ✨` →
  `https://t.me/Dollbymusicbot/room?startapp=<chat_id>` (`T:src/bot_engine.cpp:260`).
  That MiniApp belongs to a different bot (`Dollbymusicbot`), is not in this repo, and
  nothing in TinaMusic serves, authenticates, or syncs with it (see MiniApp section).
  Grep for `miniapp|web_app` in TinaMusic: zero hits; the `startapp` link above is the
  only occurrence in either repo.

---

## 1. ArcMusic

### Backend stack
- Go 1.25.7 (`A:go.mod:3`), MTProto via gogram (`github.com/amarnathcjd/gogram`,
  `A:go.mod:7`) for both the bot client and assistant (userbot) clients
  (`A:internal/core/clients.go:63,97,138`). Voice via vendored ntgcalls Go binding in
  `A:ntgcalls/` + `A:ubot/`; room playback calls `Assistant.Ntg.Play/Stop`
  (`A:internal/core/room_control.go:212,455-457`).
- MongoDB (mongo-driver v2) for settings/auth/sudo/served chats, connected at boot
  (`A:cmd/app/main.go:54-56`, `A:internal/database/database.go:15-25,31-39`).
  **Room/queue state itself is never persisted** — it lives only in the process map
  (`A:internal/core/room_state.go:23-28`); restart loses every room and queue.
- Multiple assistants: one is picked per chat and cached
  (`A:internal/core/assistant.go:81-109`, index persisted via
  `database.AssistantIndex`, wired at `A:cmd/app/main.go:75-83`).
- Boot order: platforms → Mongo → locales → clients → `modules.Init` (handlers +
  `go MonitorRooms()`) (`A:cmd/app/main.go:38-88`, `A:internal/modules/handlers.go:498`).

### Room creation
- Implicit, lazy, silent. Any command that resolves a room creates it:
  `getEffectiveRoom` → `core.GetRoom(chatID, ass, true)`
  (`A:internal/modules/helpers.go:31-51`), and `GetRoom(create=true)` →
  `createNewRoom` inserts `&RoomState{chatID, queue: [], speed: 1.0, Assistant, Data:{}}`
  into the map under lock (`A:internal/core/room_state.go:97-131`). Even read-ish
  commands (`/queue`, `/pos`, `/stop`…) go through `getEffectiveRoom`, so an empty room
  object can exist with nothing playing; "active" is derived, not stored:
  `IsActiveChat() = track != nil && playing` (`A:internal/core/room_state.go:405-413`).
- Room identity = chat_id of the group; for channel-play the room is keyed by the linked
  channel id and remembers the controlling group in `channelPlayID`
  (`A:internal/modules/helpers.go:35-50`, `A:internal/core/room_state.go:30-36,233-243`).
  One room per chat, ever — no second room, no naming, no password, no expiry while
  playing. Inactive rooms are not reaped: the monitor's delete-inactive block is
  commented out (`A:internal/modules/monitor.go:31-42`).
- Room state fields: current track/file, playing/paused/muted, speed, position,
  loop count, queue slice, shuffle flag, scheduled unmute/resume/speed timers,
  status message handle, free-form `Data` map (`A:internal/core/room_state.go:30-72`).

### Join (assistant into group, assistant into VC, user into "room")
- User join: none. Being a group member + in the VC is the whole model; there is no
  join/leave-room command, roster, or presence tracking for listeners.
- Assistant join to group: automatic on first `/play` if absent. Play flow checks
  active VC, assistant banned, assistant present, else `cs.TryJoin()` then sleeps 1s
  (`A:internal/modules/play.go:364-435`, join at `:422-432`). `TryJoin` fetches/creates
  an invite link via the bot and joins with the assistant client, with join-request
  auto-approval via bot (`A:internal/core/chat_state.go:283-386`); error taxonomy:
  admin-permission-required, invite invalid/expired, rate-limited, join-request-sent
  (`A:internal/core/chat_state.go:22-28`), surfaced as localized messages
  (`A:internal/modules/play.go:802-851`).
- No `/join`/`/userbotjoin` command exists in the handler table
  (`A:internal/modules/handlers.go:28-457`); joining is only this auto-join inside play.
- VC start/end is observed via group-call service messages and cached as
  `voiceChatActive` (`A:internal/modules/voicechat.go:18-54`); play refuses with
  "no active voice chat" if none (`A:internal/modules/play.go:401-405`).

### What is shown / frontend stack & design
- Frontend = Telegram messages only: HTML parse-mode text + inline keyboards built with
  gogram (`A:internal/core/buttons.go:85-123`), localized via YAML
  (`A:internal/locales/en.yml`). No web UI, no rich-message cards, no MiniApp button.
- Now Playing card: optional artwork as message media (unless thumbnails disabled),
  title truncated to 25 chars, linked title, duration, requester mention
  (`A:internal/modules/play.go:524-640` card build at `:596-625`;
  text template `A:internal/locales/en.yml:900-905`). The searching message is edited
  in place into the card (`utils.EOR`, `A:internal/modules/play.go:619-621`) and stored
  as the room's `statusMsg` (`A:internal/modules/play.go:621`,
  `A:internal/core/room_state.go:394-401`).
- Player keyboard (`GetPlayMarkup`, `A:internal/core/buttons.go:85-123`): row 1 =
  progress button `MM:SS ◉——— MM:SS` (10-cell bar, `A:internal/utils/get_progress.go:88-103`;
  omitted on queued cards), row 2 = `▷` resume / `II` pause / `‣‣I` skip / `⟳` replay /
  `▢` stop (callback data `room:<action>`, or `croom:<action>` for channel play; replay
  is hardcoded `room:replay` even in cplay), row 3 = Close.
- Queued card: text-only (thumbnail deliberately removed), "Added to Queue: #N" +
  title/duration/requester, same control row without progress
  (`A:internal/modules/play.go:626-675`, template `A:internal/locales/en.yml:472-477`).
- `/queue`: one text message — header, now playing, up-next list, "…and N more"
  truncation, empty tail (`A:internal/modules/queue.go:158-277`,
  templates `A:internal/locales/en.yml:522-528`). No buttons, no pagination controls.
- Live sync of the card: `MonitorRooms` ticks every 4s and edits each active,
  unpaused room's status message with a fresh progress markup (same text/entities)
  (`A:internal/modules/monitor.go:17-63`). Position is computed locally from
  `updatedAt + elapsed*speed`, clamped to duration (`A:internal/core/room_state.go:168-184`),
  not read from the stream. Only the single `statusMsg` is kept fresh; queued cards and
  older cards go stale but their buttons still act on the room.

### New-user view
- Bot added to group: one line "🎵 Thanks for adding me! Use /play [song]…"
  (`A:internal/modules/participant.go:138-149`, `A:internal/locales/en.yml:56`).
  Basic (non-super) groups: bot warns and leaves (`A:internal/modules/filters.go:28-54`,
  `A:internal/modules/helpers.go:353-360`).
- `/start` in group: one-liner `start_group` (`A:internal/modules/start.go:21-28`,
  `A:internal/locales/en.yml:893`). `/start` in DM: start image (large web-page media,
  fallback chain image → text), caption, buttons Add Me (`?startgroup&admin=invite_users`)
  / Help / Updates / Support / Source (`A:internal/modules/start.go:42-84`,
  `A:internal/core/buttons.go:133-164`, `A:internal/locales/en.yml:891`).
  Start params: only `pm_help` is handled; anything else (e.g. a room deep-link) is
  logged and falls through to the default start card (`A:internal/modules/start.go:30-47`).
- A newcomer to a group with music playing sees only the existing Now Playing card and
  `/queue` output; there is no "you joined the room / now playing for you" surface.

### Close / leave
- Close button: deletes the card message, nothing else; no permission check — anyone
  who can see the card can delete it (`A:internal/modules/cb.go:53-57`,
  registered `A:internal/modules/handlers.go:464`).
- `/stop`/`/end` (admin/auth): if paused or muted, first asks confirm with
  Resume/Unmute + Stop buttons; otherwise `DeleteRoom` + "stopped" reply
  (`A:internal/modules/stop.go:46-80`, confirm markup `A:internal/core/buttons.go:57-83`).
- `DeleteRoom`: removes from map, cleans downloaded file, `room.Stop()` =
  `Assistant.Ntg.Stop(chatID)` + state reset + timer cancel, marks destroyed
  (`A:internal/core/room_state.go:76-95`, `A:internal/core/room_control.go:204-230`).
  Note: this stops the stream; it does not make the assistant leave the group.
- Queue finished (stream-end event): room deleted, "No more songs in the queue."
  posted to the effective chat (`A:internal/modules/call.go:23-65`); download/play
  failure on advance also deletes the room (`A:internal/modules/call.go:85-112`).
- Bot removed from group / demoted (if `LeaveOnDemoted`): room + chat state deleted,
  bot (and assistant) leave the channel (`A:internal/modules/participant.go:73-95,158-170`).
  Assistant banned/restricted: room deleted (`A:internal/modules/participant.go:213-248`).
- Autoleave (sudo toggle): periodic sweep makes assistants leave groups with no active
  room (`A:internal/modules/autoleave.go:105-197`); it leaves the group, not just the VC.

### Permissions
- Command filters (`A:internal/modules/handlers.go:28-457`,
  `A:internal/modules/filters.go:28-110`):
  - Anyone in supergroup: `/play /vplay /cplay /vcplay /queue /pos /reload /authlist`.
    `/play` additionally honours play-mode: if admins-only, sender must be chat admin
    or in the per-chat auth list (`A:internal/modules/play.go:266-280`).
  - Admin-or-auth (`authFilter` = chat admin OR `database.IsAuthorized`):
    force-play variants, skip/pause/resume/replay/mute/unmute/seek/jump/speed,
    clear/remove/move/shuffle/loop/restore, stop/end, and all `c*` control variants
    (e.g. `A:internal/modules/handlers.go:166-290`). `/cqueue` is auth-gated while
    `/queue` is public (`A:internal/modules/handlers.go:257-260` vs cqueue at `:354-357`).
  - Admin only: `/addauth /delauth /playmode /cmddelete`, language
    (`A:internal/modules/handlers.go:302-457` tail block).
  - Sudo/owner only: autoleave, active-VC list, broadcast, maintenance, eval etc.
- Admin check: cached admin id list, 30-min TTL, refreshed on participant updates;
  anonymous-admin/private shortcut `chatID == userID` returns true
  (`A:internal/utils/admins.go:17-36`, `A:internal/modules/participant.go:67-95`).
- **Callback buttons are stricter than commands and inconsistent with their name:**
  `checkAdminOrAuth` checks only `IsChatAdmin` — auth-list users who may `/skip` by
  command cannot use the card buttons (`A:internal/modules/cb.go:150-160`, applied at
  `:110-113`), plus a 5s per-user-per-chat flood lock (`A:internal/modules/cb.go:162-176`).
  Close and progress buttons have no check at all (`A:internal/modules/cb.go:53-62`).
- **Channel-play buttons look dead:** markup emits `croom:<action>`
  (`A:internal/core/buttons.go:63-66,87-90`) and `roomHandle` parses it
  (`A:internal/modules/cb.go:67-97`), but the only registered callback pattern is
  `^room:(\w+)$` (`A:internal/modules/handlers.go:466`) — no `croom:` pattern is
  registered anywhere (grep: only buttons.go emits it). Code-reading conclusion:
  cplay card buttons never dispatch. (Not live-tested.)

### Queue sync
- Single source of truth = the room's in-memory slice, mutex-guarded; `Queue()` returns
  a copy (`A:internal/core/room_state.go:287-296`). Enqueue happens inside
  `RoomState.Play` when already playing and not forced
  (`A:internal/core/room_control.go:30-73`); playlist remainder appended via
  `AddTracksToQueue` (`A:internal/core/room_queue.go:103-114`). Queue limit default 10
  (`A:internal/config/config.go:110`), checked before search
  (`A:internal/modules/play.go:323-330`).
- Advance: ntgcalls stream-end → `NextTrack` (loop replay, else shuffle = random index
  per advance, else FIFO pop) → download → play → new Now Playing card
  (`A:internal/modules/call.go:23-134`, `A:internal/core/room_queue.go:16-58`).
  `is_transitioning` flag in room `Data` guards double-advance
  (`A:internal/modules/call.go:44-53`).
- Mutations: remove by 1-based index, clear (saves `last_queue` for `/restore`),
  move, shuffle flag, loop count (`A:internal/core/room_queue.go:60-114`,
  `A:internal/modules/queue.go:280-464`). No versioning/ETag; every viewer sees the
  same state only by re-running `/queue` or watching the 4s progress edit. No push
  channel to clients — Telegram message edits are the sync mechanism.
- Duplicate `/cplay` registration: two handler entries for `cplay` exist, one public
  (`A:internal/modules/handlers.go:171-175`) and one auth-gated in the c* block
  (`(cplay|cvplay)` with `authFilter`); which wins depends on gogram dispatch order —
  not resolved by reading alone.

### MiniApp
- None. No web_app button, no startapp link, no initData validation, no room API.
  The bare HTTP listener serves no routes (`A:cmd/app/main.go:90-98`).

---

## 2. TinaMusic

### Backend stack
- C++20 single binary (`T:CMakeLists.txt:2,8-29`: libcurl, vendored ntgcalls lib,
  yaml-cpp, pthread). Bot side = Telegram **Bot API over HTTPS long-polling**
  (`https://api.telegram.org/bot<token>/`, `getUpdates` with
  `allowed_updates: ["message","callback_query"]` only)
  (`T:src/tg_client.cpp:46,118-123`, poll loop `T:src/bot_engine.cpp:368-393`).
  Because only message/callback updates are requested, there is no bot-added,
  member-join/leave, or VC start/end handling at all.
- Voice side = in-repo "TinaProto" MTProto client with assistant string session
  (`T:src/main.cpp:95-108`, `T:include/tinaproto/`), driven through `AudioEngine`
  sessions map keyed by chat_id (`T:include/audio_engine.hpp:95-116`,
  `T:src/audio_engine.cpp:108-257`). FFmpeg checked at boot (`T:src/main.cpp:85-90`).
- Persistence: one JSON file `data/bot_database.json` (chat configs, sudo, blacklist,
  served chats) written via tmp+rename (`T:include/database.hpp:69,112`,
  `T:src/database.cpp:51-98`). **Queue/room state is in-memory only**
  (`T:include/queue_manager.hpp:53-101`); restart loses it. Chat config stores
  `play_mode`, `admin_mode`, `auth_users`, `channel_play_id`, autoplay, thumbnails
  (`T:include/database.hpp:51-62`, `T:src/database.cpp:73-84`) — see Permissions:
  most of it is never enforced.
- Extra listener: raw TCP HTTP-ish IPC on `127.0.0.1:8056`, unauthenticated, accepts
  a JSON body `{"chat_id": N}` and calls `OnTrackEnded(N)` (advance queue)
  (`T:src/bot_engine.cpp:2170-2213`, started `T:src/bot_engine.cpp:370-374`).
  Localhost-only, but any local process can skip/end any chat's playback; it is a
  stream-end callback channel, not a room API (no read endpoints, no auth, no CORS).

### Room creation
- No room object. Two parallel per-chat maps are the "room":
  `QueueManager::queues_` (`chat_id → ChatQueueData{pending deque, active track,
  status, loop, history, last_cleared, played_ids, mutex}`)
  (`T:include/queue_manager.hpp:53-101`) and `AudioEngine::sessions_`
  (`T:include/audio_engine.hpp:115-116`).
- Creation is lazy via `GetOrCreateQueue`, called even by pure getters
  (`GetCurrent`, `GetPending`, `QueueSize`…) so merely asking creates the entry;
  entries are never erased (`T:src/queue_manager.cpp:50-59,111-220`).
- Identity = `msg.chat.id` exactly. `c*` commands (`/cplay`, `/cqueue`, `/cstop`…)
  dispatch to the same handlers with the same chat id
  (`T:src/bot_engine.cpp:440-463`); `/channelplay` stores `channel_play_id`
  (`T:src/bot_engine.cpp:1791-1811`) but nothing ever reads it to reroute playback
  (grep: only store/load in `T:src/database.cpp:81,133`). Channel play is a label,
  not a separate room.

### Join
- User join: none, same as ArcMusic — group + VC membership is the model.
- `/join` / `/userbotjoin` / `/assistantjoin` exists (`T:src/bot_engine.cpp:448-449`)
  and replies "Assistant has joined successfully!" — but `AudioEngine::JoinChat`
  is a stub that ignores all arguments and `return true`
  (`T:src/audio_engine.cpp:127-132`; handler `T:src/bot_engine.cpp:917-949`).
  Code-reading conclusion: /join always reports success and joins nothing; the real
  assistant entry happens (if at all) inside TinaProto `Play`
  (`T:src/audio_engine.cpp:31-41`). Assistant username falls back to hardcoded
  `"Yzcxxy"` (`T:src/audio_engine.cpp:134-139`, also `T:src/bot_engine.cpp:782,929`).
- `/play` in private chat is refused with add-me card; in group it resolves the track,
  exports an invite link via Bot API, and calls `StartPlayback`
  (`T:src/bot_engine.cpp:732-848`, invite export `T:src/tg_client.cpp:257`).
  Errors mapped: `NO_ACTIVE_GROUP_CALL`, `ASSISTANT_NOT_IN_CHAT` (+ Add Assistant
  button), generic (`T:src/bot_engine.cpp:770-805`).

### What is shown / frontend stack & design
- Frontend = Bot API messages: HTML text with `<blockquote>`/`<blockquote expandable>`,
  small-caps unicode styling, inline keyboards as raw JSON
  (`T:src/bot_engine.cpp:144-365`, templates `T:locales/en.yml:925-955`).
  No `sendPhoto` anywhere (grep: zero) — thumbnail is a 🎵 emoji wrapped in a link to
  the thumbnail URL inside the text (`T:src/bot_engine.cpp:811-820`).
- Now Playing card: blockquote header + track link/duration/requester
  (`T:locales/en.yml:951-955`), edited into the "Resolving media…" wait message
  (`T:src/bot_engine.cpp:750-752,821-825`). Queued card similar with queue index,
  **no buttons** (`T:src/bot_engine.cpp:827-847`, `T:locales/en.yml:503-507`).
- Player keyboard (`MakePlayerMarkup`, `T:src/bot_engine.cpp:208-265`): progress row
  (12-cell `─🔘─` bar), `▷ II ‣‣I ▢`, `15s- ⟳ 15s+`, Close, and the external
  Join Room MiniApp URL row. Callback data embeds chat id:
  `room:<chat_id>:<action>` (`T:src/bot_engine.cpp:238-258`) — but the callback
  handler ignores the embedded id and acts on `cb.message.chat.id`
  (`T:src/bot_engine.cpp:1894-1898,1975-2063`), so cards cannot be used cross-chat.
- **Progress is mostly fake:** 11 call sites pass hardcoded `(0, 240)`
  (e.g. `T:src/bot_engine.cpp:823,913,1141,2238`), so the bar shows 00:00/04:00
  regardless of track. Only `/player` passes real position/duration
  (`T:src/bot_engine.cpp:672-693`). There is no periodic edit loop — the card never
  updates after sending; sync = send a new card / run `/player` or `/queue`.
- `/queue`: single text message, now playing + numbered pending list, no truncation,
  no buttons (`T:src/bot_engine.cpp:1193-1218`). `/player` re-sends a fresh card
  (or "nothing playing" + start markup) (`T:src/bot_engine.cpp:672-693`).

### New-user view
- Bot added to group: nothing (member updates not subscribed, see Backend).
- `/start` private: blockquote greeting + quick guide, buttons Add Me
  (`?startgroup&admin=invite_users`) / Help / Updates / Support
  (`T:src/bot_engine.cpp:569-602`, markup `T:src/bot_engine.cpp:144-164`).
  `/start` in group: one-liner + same start markup (`T:src/bot_engine.cpp:596-602`).
  Start parameters are not parsed at all — a `?start=<room>` deep link lands on the
  generic card (`HandleStart` never reads args, `T:src/bot_engine.cpp:569-602`;
  dispatch passes no args, `T:src/bot_engine.cpp:436-437`).
- `/help` in group redirects to PM via `?start=pm_help` button
  (`T:src/bot_engine.cpp:604-627`) — which, per above, opens the generic start card,
  not help.

### Close / leave
- Close button: deletes the message, no permission check
  (`T:src/bot_engine.cpp:1900-1904`).
- `/stop`/`/end` and card ▢: `StopPlayback` (session stop + TinaProto stop) +
  `QueueManager::Clear`, reply/edit "Playback Stopped and Queue Cleared"
  (`T:src/bot_engine.cpp:1184-1191,2043-2049`, `T:src/audio_engine.cpp:157-167`).
  No confirm step even if paused/muted. Assistant does not leave the group;
  queue entry object remains (emptied), never erased.
- Queue finished: stream-end (`OnTrackEnded`) advances, else autoplay related track,
  else stop + clear + "queue empty" message (`T:src/bot_engine.cpp:2215-2269`).
  Skip-to-empty does the same minus clear in one path
  (`T:src/bot_engine.cpp:1170-1182`).
- Autoleave: toggle stored in DB (`T:src/bot_engine.cpp:1680-1712`) but no sweep,
  timer, or leave call reads it (grep: only store/load/status). It does nothing.
- No handling for bot removed/demoted/assistant banned (updates not subscribed).

### Permissions
- **Effectively none for room control.** Dispatch (`T:src/bot_engine.cpp:395-567`)
  checks only blacklist (user or chat) before routing (`T:src/bot_engine.cpp:403-407`).
  Play, force-play, pause/resume/mute/skip/stop/queue/clear/remove/move/shuffle/loop/
  seek/speed/replay/join/settings/language/autoplay handlers contain no admin, auth,
  play-mode, or admin-mode check — the stored `play_mode`/`admin_mode`/`auth_users`
  (`T:include/database.hpp:51-62`) are only displayed/toggled
  (`T:src/bot_engine.cpp:291-348,1512-1575,2070-2100`), never consulted on the
  action path (grep for enforcement in play/control/callback paths: none).
- `/auth` authorizes **the sender themself**; `/unauth` removes themself; no admin
  gate (`T:src/bot_engine.cpp:1340-1352`). Since auth is never checked, it is cosmetic.
- Callback path has not even the blacklist check: `ProcessCallback` acts on
  close/autoplay/room/settings/language for any clicker
  (`T:src/bot_engine.cpp:1894-2168`). Anyone who can see a player card can pause,
  skip, stop, seek; anyone can toggle settings from a settings card.
- Real gates exist only for global ops: sudo/owner for broadcast/block/autoleave/
  logger/active (`T:src/bot_engine.cpp:1322,1400-1466,1681,1715`), owner-only for
  addsudo/delsudo/shell/restart/eval (`T:src/bot_engine.cpp:1380,1390,1483,1503,1783`).

### Queue sync
- One in-memory deque per chat, mutex per queue + registry mutex
  (`T:src/queue_manager.cpp:45-59`). `Enqueue`: first track becomes active, rest
  pending (`T:src/queue_manager.cpp:61-72`); `EnqueueForce`: current pushed to front
  of pending, new track active (`T:src/queue_manager.cpp:74-84`); `Next`: history
  push, loop re-appends current to pending tail, pop front
  (`T:src/queue_manager.cpp:86-109`). Clear/restore/remove/move/shuffle as expected
  (`T:src/queue_manager.cpp:123-220`). No queue limit found in play path.
- Ordering caveat in `/play`: playback is started **before** the queue is cleared and
  the track enqueued (`T:src/bot_engine.cpp:767-809`), and on start failure the whole
  queue is cleared (`T:src/bot_engine.cpp:770-771`) — a failed first play wipes any
  pre-existing pending queue. Skip/autoplay enqueue-then-play ordering differs per
  path (`T:src/bot_engine.cpp:1107-1182,1998-2042,2240-2262`).
- Sync to viewers: none push-based. State changes emit a new/edited Telegram message;
  stale cards remain clickable and act on current state. No version, no presence,
  no cross-device state. The localhost IPC (above) is the only non-Telegram input,
  and it can only trigger advance, not read state.

### MiniApp
- Only the hardcoded outbound link on every player card:
  `https://t.me/Dollbymusicbot/room?startapp=<chat_id>` (`T:src/bot_engine.cpp:260`).
  - It points at a **different bot's** MiniApp (`Dollbymusicbot/room`), not a TinaMusic
    web app; no frontend code, bot username config, or URL config for it exists in repo.
  - `startapp` payload is the raw chat_id in plaintext — no signature, expiry, or
    membership proof generated by TinaMusic; whatever that MiniApp shows/controls, it
    cannot be verifying against TinaMusic state through any code here (no API, no
    webhook, no shared secret; the only inbound channel is the unauthenticated
    localhost IPC, unreachable from a MiniApp backend unless co-hosted).
  - It is a plain URL button, not a `web_app` button, so it opens via t.me deep link.
  - Code-reading conclusion: decorative/copied button; joining that "room" does not
    join this chat's queue in any way implemented in this repo. (External MiniApp
    itself not inspected — out of repo scope.)

---

## 3. Side-by-side

| Aspect | ArcMusic | TinaMusic |
|---|---|---|
| "Room" = | `RoomState` per chat_id in process map (`A:internal/core/room_state.go:23-30`) | `ChatQueueData` + audio session per chat_id (`T:include/queue_manager.hpp:53-101`) |
| Creation | Lazy on any room command (`A:internal/modules/helpers.go:31-51`) | Lazy on any queue getter (`T:src/queue_manager.cpp:50-59`) |
| Join link/code | None | None (external MiniApp link only, see below) |
| User join/leave/roster | None; group+VC membership | None; group+VC membership |
| Assistant join | Auto-join on /play via invite link + join-request approval (`A:internal/core/chat_state.go:283-386`) | /join is a stub returning true (`T:src/audio_engine.cpp:127-132`); real entry inside TinaProto Play |
| Frontend | Telegram HTML card + inline keyboard, artwork media (`A:internal/modules/play.go:596-625`) | Telegram blockquote card + inline keyboard, emoji-thumb link, no photo (`T:src/bot_engine.cpp:208-265`) |
| Progress sync | 4s monitor edits status card (`A:internal/modules/monitor.go:17-63`) | Static; mostly hardcoded 0/240 (`T:src/bot_engine.cpp:823` et al.) |
| Backend | Go + gogram MTProto + ntgcalls + Mongo (settings only) | C++20 + Bot API polling + TinaProto MTProto + JSON file (settings only) |
| Queue storage | In-memory slice, limit 10 default (`A:internal/config/config.go:110`) | In-memory deque, no limit found |
| Advance trigger | ntgcalls stream-end (`A:internal/modules/call.go:23-65`) | TinaProto stream-end + localhost IPC `{"chat_id"}` (`T:src/bot_engine.cpp:2170-2213`) |
| Close button | Deletes card, anyone (`A:internal/modules/cb.go:53-57`) | Deletes card, anyone (`T:src/bot_engine.cpp:1900-1904`) |
| Stop | Admin/auth; confirm if paused/muted; room deleted (`A:internal/modules/stop.go:46-80`) | Anyone; no confirm; queue cleared, entry kept (`T:src/bot_engine.cpp:1184-1191`) |
| Control permissions | Commands admin-or-auth; card buttons admin-only (name says otherwise) (`A:internal/modules/cb.go:150-160`) | None enforced; modes/auth stored but unused; /auth self-service (`T:src/bot_engine.cpp:1340-1352`) |
| Channel play | Real: room keyed by linked channel (`A:internal/modules/helpers.go:35-50`), but croom: buttons unregistered (`A:internal/modules/handlers.go:466`) | Label only: id stored, never used (`T:src/bot_engine.cpp:1791-1811`) |
| Autoleave | Real sweep, assistant leaves idle groups (`A:internal/modules/autoleave.go:105-197`) | Toggle stored, never acted on (`T:src/bot_engine.cpp:1680-1712`) |
| MiniApp | None | Hardcoded link to another bot's MiniApp, raw chat_id startapp, no backend (`T:src/bot_engine.cpp:260`) |
| Persistence of room/queue | None (restart = gone) | None (restart = gone) |
| New-user surface | Bot-added line, DM start card with Add Me (`A:internal/modules/start.go:21-84`) | No bot-added handling; generic start card, params ignored (`T:src/bot_engine.cpp:569-602`) |

## 4. What is NOT here (either repo)

- No shareable room URL/code, no guest join, no listener list/presence, no host role,
  no room title/cover/settings page, no web frontend (React/Next/Vue/etc. — no such
  files in either tree), no WebSocket/SSE sync, no REST room API, no initData auth,
  no cross-chat or cross-device queue view. The only "sync" is Telegram message
  edits/new messages in the same group.
- No queue persistence or recovery after restart; no multi-instance coordination
  (single process maps; ArcMusic's Mongo and TinaMusic's JSON hold settings only).

## 5. Audit limits

- Read-only code audit; nothing built/run, no live bot tested. Dispatch-order questions
  (ArcMusic duplicate `cplay`, gogram pattern matching for `croom:`) and TinaProto's
  internal VC join are marked as code-reading conclusions where they occur.
- The external `Dollbymusicbot` MiniApp was not inspected; only TinaMusic's side of
  the link (one hardcoded URL) is evidenced.

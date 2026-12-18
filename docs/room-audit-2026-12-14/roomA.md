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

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

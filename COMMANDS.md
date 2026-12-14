# Parlay — Unified Command Inventory

Date: 2026-11-02 (Phase 4); updated 2026-11-03 (Phase 6, Phase 9,
Phase 9 gaps — coordinator rulings on port-engines-gaps.md);
updated 2026-11-03 (Phase 4, Worker C — code-grounded pass against
`services/core-cpp/src/dispatcher.cpp` + `services/backend-go`).
Deduped from NoxBeats (15 modules, 35 `c*` channel commands,
including `/caskip`, Phase 6), Yukki-Go / ArcMusic / TgMusicBot, TGVCBot /
remix, ParvatiMusic. Implemented in
`services/core-cpp/src/dispatcher.cpp` (8,880 lines, route table
with Scope/Perm + full alias map) with all core-facing strings in
`services/core-cpp/src/ui_texts.hpp` (2,376 lines). Every command
dispatches to a real UDS call or a real Store action — no stub
replies — except retired `/engine`. Contract
`contracts/ipc.json` v0.4.0 (**117 actions**; step 8 count, step 7 may add).

Permission levels: **O**wner > **S**udo > **A**dmin/auth-user >
**E**veryone. `admin_mode` 0/1/2 and `play_mode` (admins/everyone)
gate playback control; `/maintenance` toggle is owner-only, and while maintenance is on sudo (owner included) passes; token-bucket rate
limit (per-chat 5 burst / 1.0/s refill, per-user 3 / 1.0/s). Channel commands (`c*`) run the same command against a
linked channel (`via_channel=true`, 35 commands).

`play_mode` gates `/play` (and its force/video variants) only.
Every other playback/queue command uses the admin gate
(`canManageVc`: sudo, chat admin, auth user, or everyone when
`admin_mode` is 2). Secondary names also registered but not listed
below: `/lyric`, `/language`, `/thumb`, `/reload`, `/rmsudo`,
`/sudolist`, `/ev`, `/sh`, `/exec` (plus ~70 aliases — see the
`aliases_` map in `registerCommands`).

## Playback

| Command | Args | Who | Implements (IPC / service) |
|---|---|---|---|
| `/play` | `<song, link or id>` (`-f` force, `-v` video) | play_mode | `vc.play` → backend-go (single backend, UDS) |
| `/playforce` | same as play, forces | play_mode | `vc.play` (force) |
| `/vplay`, `/vplayforce` | `<YouTube link/id/name>` exact video, <=720p, in VC; never audio fallback | play_mode | `vc.play` `video=true` |
| `/playplaylist` | — | play_mode | playlist → `vc.play` |
| `/pause`, `/resume` | — | admin | `vc.pause` / `vc.resume` |
| `/skip`, `/next` | — | admin | `vc.skip` (resets loop) |
| `/previous`, `/prev`, `/back` | — | admin | `vc.previous` (play-history stack; displaced track waits next; works after `/end`) |
| `/request`, `/vote` | `<song>` | E | opens a queue vote (`queue.vote` tallies; Approve/Decline card; requester notified) |
| `/stop`, `/end` | — | admin | `vc.stop` |
| `/join` | — | admin | `vc.join` UDS; the backend drives the JoinRequest handshake and the core runs TDLib joinVideoChat on the assistant session |
| `/live` | `[join \| stop \| status \| persona [1-30 \| voice] \| transport [auto\|token\|apikey]]` | admin_mode (status: everyone) | Gemini Live AI voice (step 3): `livevoice.join/leave/status/persona/transport` UDS; rich status card + styled buttons; music arbiter-pauses while AI holds output |
| `/tem` | `[1-30 \| voice name]` | admin_mode | live-voice template pick (30 Gemini voices), persisted per chat |
| `/loop` | `[n 0-10 \| queue \| off]` | admin | `vc.loop` (`queue` = loop-queue mode, whole queue repeats; `off` clears both) |
| `/seek` | `<sec>` (min 10) | admin | `vc.seek` |
| `/seekback` | `<sec>` | admin | `vc.seek` (back) |
| `/jump` | `<mm:ss>` | admin | `vc.seek` |
| `/speed` | `[0.5–4.0]` | admin | applied live via `vc.speed` (room store + zero-restart DSP parameter push; recorded for the next track when nothing plays, reply says which) |
| `/bass` | `[0–100]` | admin | applied live via `vc.bass` (same live/recorded reporting as `/speed`) |
| `/mute`, `/unmute` | — | admin | `vc.mute` UDS (backend ntgcalls mute) |
| `/replay` | — | admin | `vc.seek` 0 |
| `/player` | — | E | now-playing card (photo when thumbnail on, 5-row control keyboard, 9-stage `◉` progress bar) |
| `/menu` | — | admin | remix control panel (current + next track, merged control keyboard; panel presses are requester-only) |
| `/now` | — | E | current track + requester |

## Queue

| Command | Args | Who | Implements |
|---|---|---|---|
| `/queue`, `/playing` | — | E | `vc.queue` list / `vc.now_playing` |
| `/clear` | — | admin | lists queue first, then `vc.queue` clear (so `/restore` works) |
| `/restore` | — | admin | re-adds cleared queue, skips still-playing track |
| `/remove` | `<n\|n-m\|n,m,...>` | admin | `vc.queue` remove (single, range, or list; 1-based up-next numbers) |
| `/move` | `<a> <b>` | admin | atomic backend `vc.queue` action=move (1-based up-next numbers) |
| `/shuffle` | — | admin | atomic backend `vc.queue` action=shuffle (one-shot waiting-queue shuffle) |
| `/pos` | — | E | current position |
| `/autoplay` | `[on\|off\|lang\|mood]` | admin | Store only (core `autoplay` / `ap_lang` / `ap_mood` chat fields); never calls `vc.autoplay` — the backend room is not told |
| `/autoplay-skip`, `/askip` | — | admin | `vc.autoplay_skip` |

## Playlists

| Command | Args | Who | Implements |
|---|---|---|---|
| `/addplaylist` | `<song\|url>` | E | Store (max 100/user) |
| `/playlist` | — | E | Store list |
| `/rmplaylist` | `<n\|name\|all>` | E | Store remove |
| `/clearplaylist` | — | E | Store clear |
| `/createplaylist` | `<name>` | E | Store named playlist (max 10/user, id = 12-hex) |
| `/deleteplaylist` | `<name\|id>` | E | Store named playlist delete |
| `/addtoplaylist` | `<playlist> <song\|link>` | E | Store named playlist add (resolved via search) |
| `/removefromplaylist` | `<playlist> <n>` | E | Store named playlist remove |
| `/playlistinfo` | `<name\|id>` | E | Store named playlist info card |
| `/myplaylists` | — | E | Store named playlist list |

## Search / download / lyrics / radio / share

| Command | Args | Who | Implements |
|---|---|---|---|
| `/search` | `<query>` \| `album\|playlist\|artist <query>` | E | `search.query` (backend-go; `ne:` → NetEase); numbered buttons (5/row), 10/page pagination (purge-old-pages setting deletes the old page), tap-to-play, or reply with the result number (5 s per-user cooldown). Typed form lists Deezer albums/playlists/artists; tapping opens the tracklist card with Play all / Download all (zip) |
| `/genre` | `[name]` | E | Deezer genre browse: genre buttons → that genre's top tracks as a playable search card |
| `/cleanup` | `[preview] \| audioless [preview]` | sudo | `download.cleanup`: idle orphan downloads, or `audioless` = release folders holding no audio (sidecars only); library-indexed and live-run folders protected |
| `/download` | `<song or link>` | admin | `download.youtube` / `download.spotify` / `download.deezer` / `download.tiktok` / `download.navidrome`; in-place progress message, Spotify playlist/album → zip-or-one-by-one picker, lossy-fallback prompt, FX prompt after delivery |
| `/lyrics` | `[song]` | E | current track → card (chunked at 4096); named song → `.lrc` document with expandable lyric caption (NetEase); when `netease.lyrics` returns `lrc_path` the backend-written file is sent, otherwise the core writes its own stripped copy |
| `/radio` | `[station]` | admin | `radio.list` (no arg) / `radio.start` + `vc.play` of the stream URL (station) |
| `/new` | `<station>` | admin | `radio.start` (group only) |
| `/destroy` | — | admin | `radio.stop` (group only) |
| `/manage` | — | admin | `radio.status` card (group only; no listener counts — the backend reports 0 always, no listener accounting exists, so the card omits them) |
| `/room` | `[5m-24h]` | E | listen room (step 4): DM creates a personal room (reply invites that user), group ensures the group room; rich room card + Open room Mini App link + owner pause/resume/skip callbacks (`listenroom.*`) |
| `/rooms` | — | E | list caller's active listen rooms with Open buttons (`listenroom.list`) |
| `/share` | `<song>` | E | `share.create` → anonymous link; core keeps creator→token mapping for `/start share_<token>` and My Link |
| `/engine` | `[anything]` | admin | retired — answers that there is one unified backend and no engine to switch (arguments ignored) |

## Settings (chat)

| Command | Args | Who | Implements |
|---|---|---|---|
| `/playmode` | `[admin\|everyone]` | admin | Store |
| `/settings` | — | admin | inline settings panel (toggles + timer 2–7 min, group only); Quality section (bitrate / frame size) renders from `quality.get` and writes `quality_*` overrides via `chat.settings` |
| `/quality` | — | admin | quality card: effective Opus values (bitrate / frame size / complexity / VBR / FEC / DTX) with source per field (store / config file / profile / default) + "applies on next join" note; group only; backend `quality.get` (core UI: routing-table C102, Contract) |
| `/download-settings` | — | E | per-user download prefs (format / YouTube mode / path template); template set by free text afterwards (prefs stored, not yet sent to the backend — the `download.prefs` UDS action exists but the core does not call it yet) |
| `/adminmode` | `[admin\|adminauth\|everyone]` | admin | Store |
| `/cmddelete` | `[on\|off]` | admin | Store |
| `/cleanmode` | `[on\|off\|minutes 1–1440]` | admin | Store + background sweeper |
| `/thumbnail`, `/nothumb` | `[on\|off]` | admin | Store |
| `/channelplay` | `<@channel\|id\|disable>` | admin | Store |
| `/userbot` | — | E | assistant status |
| `/autoleave` | — | sudo | Store |
| `/clearass`, `/clearassistants` | — | sudo | Drop all per-chat assistant assignments + evictions (pool failover re-picks on next join) |
| `/leaveall` | — | sudo | Stop live calls; every pool assistant leaves every group/channel |
| `/lang` | — | admin | English-only (no locale files yet) |

## Admin / sudo / auth

| Command | Args | Who | Implements |
|---|---|---|---|
| `/auth`, `/unauth` | `<user>` (reply) | admin | Store auth users (max 25/chat, revoke buttons in `/authlist`) |
| `/authlist` | — | admin | Store list (rich, with per-user revoke buttons) |
| `/admincache` | — | admin | refresh admin list (600 s cooldown) |
| `/blacklist`, `/unblacklist`, `/whitelist` | `<user\|chat>` | sudo | Store |
| `/blacklisted` | — | sudo | Store list |
| `/addsudo`, `/delsudo` | `<user>` | owner | Store sudoers |
| `/listsudo` | — | E | Store sudoers (anyone may list) |
| `/ac`, `/activevc` | — | sudo | list active voice chats |
| `/broadcast` | reply + `[-copy\|-nochat\|-user]` | sudo | fan-out, 200 ms spacing, failures as `errors.txt` attachment (inline fallback if the upload fails); cancel button on the progress message; delivered copies recorded with a Delete-broadcast-copies cleanup button; `/stop_gcast` / `/stop_broadcast` stop a running broadcast |
| `/maintenance` | `[on\|off]` | owner (toggle); sudo passes while on | Store `maintenance` flag |
| `/restart` | — | sudo | confirm card (Restart / Replay) while a song plays, else exit 42 |
| `/eval` | `<shell>` | owner | real `sh -c`, 60 s timeout |
| `/logs` | — | sudo | log tail |
| `/logger` | `[on\|off]` | sudo | toggles log forwarding to the configured logger chat (on with no logger id answers honestly) |

## Tools / stream

| Command | Args | Who | Implements |
|---|---|---|---|
| `/ping`, `/alive` | — | E | ping card (latency, uptime, RAM/CPU/disk; PING_IMG photo when set) |
| `/stats` | — | E | stats card (system / memory / server / bot incl. served chats/users / versions); served sets recorded on every dispatched command |
| `/id` | — | E | this chat's id |
| `/keyboard` | `[on\|off]` | E | persistent reply keyboard |
| `/about` | — | E | about card |
| `/status` | — | E | real file-id cache counts (total / this chat / this user, `library.stats`) + NetEase auth/cookie health + per-provider health (ok/degraded/unconfigured/unreachable/unknown from resolver history + config; Soulseek probed live); in a group, also the assistant VC activity card (call/membership/transport) |
| `/library` | `[query]` | E | browse library albums/tracks (`library.browse`) with per-track tag-preview buttons (`library.tags`, `pl:lib:tags:`) |
| `/maintain` | `[query]` | sudo | fill-missing tag preview + apply/stop buttons (`library.maintain.*`, mp3/flac native tags; preview 2 h, changed files refuse apply) |
| `/retag` | `[query]` | sudo | canonical retag preview + apply/stop buttons (`library.retag.*`) |
| `/resolve` | `<url>` | E | cross-service resolve (Apple/Spotify/Tidal/Shazam/YouTube/Deezer → canonical Deezer, `link.resolve`) |
| `/nelogin` | `[status]` | sudo | NetEase QR login: QR photo + 1 s poll caption edits (waiting/scanned/expired/success), cancel button; cookie persisted backend-side, watcher DMs sudoers on death |
| `/setcachechat` | `[chat-id\|@user\|off]` | sudo | cache chat for inline audio pre-uploads (bare in a group = this chat; unset = requester DM, deleted after capture) |
| `/upload` | — | sudo | upload/import intake status + pending list with keep/identify/reject buttons (`upload.*`); drop folder + token/loopback web `POST /upload` |
| `/import` | `<pending-id> <url\|deezer-album-id>` | sudo | manual-match a pending upload and file it Artist/Album into the library |
| `/compass` | `on\|off\|reset\|delete\|count [1-10]\|suggestions` | E | Compass recommendations (step 5): opt-in hourly picks DM'd as a rich card with styled -/+ feedback; `on` needs DM + prior `/start`; inline query `compass` lists picks |
| `/mood`, `/recs` | — | E | ML companion picks now (`ml.recommend` via backend broker; ml down = honest unavailable) |
| `/never` | `[artist]` | E | ML never-play preference (`ml.prefs`) |
| `/anchor` | — | E | ML anchor track preference (`ml.prefs`) |
| `/adventurous` | `[0-1]` | E | ML exploration level (`ml.prefs`) |
| `/why` | — | E | why this pick (`ml.why`) |
| `/digest` | — | E | ML digest (`ml.digest`) |
| `/journal` | — | E | listening journal (`ml.journal`) |
| `/feellike` | `<mood or song>` | E | ML feels-like picks (`ml.feel_like`) |
| `/listen` | `<query>` | E | ML listen-to resolve (`ml.listen_to`) |
| `/repo` | — | E | source-code link button |
| `/json` | — | E | raw update JSON |
| `/bug` | `<text>` | E | report |
| `/privacy` | — | E | privacy note |
| `/speedtest` | — | sudo | real measured probe via backend `tools.speedtest` (Cloudflare 25 MB down / 8 MB up / ping; failure reported as failure) |
| `/setrtmp` | `<url> <key>` | E (DM only) | stores the RTMP target + key (key never echoed back) |
| `/stream`, `/streamstop` | `<key\|url>` | admin | ffmpeg fork/exec, one child per chat, key scrubbed |
| `/streamstatus` | — | E | reports the per-chat ffmpeg child, if any |
| `/start`, `/help` | — | E | start card / help menu + topics + per-command help (`/help` works in groups too — it replies with a DM prompt); `/start spotify----<id>` downloads the track named by an inline search result (deep link from the `[Open in Parlay Bot]` button) |

## Callback namespace (Phase 9)

Every inline button the core sends uses `pl:<domain>:<verb>[:<arg>…]`
(UI_INVENTORY.md §1, 64-byte limit, colon-separated). Domains:
`help`, `start`, `close`, `player`, `queue`, `set`, `lang`, `dl`,
`bcast`, `auth`, `search`, `vote`, `share`, `del`, `lossy`,
`restart`, `dlset`, `spotify`, `compass`, `live`, `ml`,
`cleanup`, `lib`, `up`, `ne`, `noop`. Unknown or over-long callbacks get a
polite alert, never a crash. Card presses are admin-or-requester
gated (sudo / chat admin / auth user / `admin_mode` 2); `/menu`
panel presses are requester-only and silently ignored for others.

## Inline mode (Phase 9 gaps, §13)

The core answers `inline_query` updates itself (`answerInlineQuery`,
via the TDLib poll loop — `getUpdates` is gone). Modes mirror the
backend's `search.inline` (`internal/search/inline.go`): `np` / `s` /
`l` / `help` match the whole
query; `lib` / `del` / `audio` / `search` take an argument after a
space (bare `lib`/`del`/`audio` also work); empty or <3-char queries
get the hint button (`np  s  l  lib  del — or type to search`,
`start_parameter=help`). `search.inline` request carries
optional `chat_id` (contract v0.3.1) — the core passes it for `np` /
`s` / `l` only, taken from `last_chat:<user>` (the user's most recent
group chat, recorded on group text/commands and callback presses; an
inline query carries no chat id). `l` fetches the lyrics text via
the `vc.lyrics` UDS action with the same `chat_id` and renders the article
(`Lyrics: {title}`, first 100 chars in the description, plain lyrics
truncated to 4000 chars + `\n...`). `lib` renders library browse
articles, `audio` renders real cached-audio results (known file_id,
else pre-upload to the cache chat / requester DM and cache it;
honest not-cached article on failure), `del` renders delete-confirm
articles (`pl:del:yes/no:<token>`, also drops the file-id cache
entry); `np` uses cached audio when a file_id is known. `help` →
two articles listing the inline modes;
bare `search` → `Please enter a keyword`; no matches → `No results
found`. Search tracks render as audio results when a `stream_url` is
known, otherwise as articles — both with the `[Open in Parlay Bot]`
button (`https://t.me/{bot}?start=spotify----{track id}`); the last
search results are kept per user (`inlinesearch:<user>`) so the deep
link can resolve the track to a URL. Blacklisted users and (under
maintenance) non-sudo users get empty results, silently. `np` renders
a plain audio result, not cached audio — the Track carries no
`file_id`.

## TS / Rust extras (same commands, engine-local)

- TGVCBot/remix: reply-to-audio play (`telegram` provider),
  per-user search buttons, search sessions, admin-gated panel
  (`panel_shuffle/skip/pause/resume/mute/unmute/voldec/volinc/update`).
- ParvatiMusic: `c*`/`f*`/`v*` command variants, VC ops,
  moderation, lists, system, sticker commands — mapped onto the
  table above (variants are aliases in the core route table).

## Not yet (named, with reason)

- `/volume`: no core command exists (removed from the table above, Phase 6
  — it was listed but never routed). Volume lives as the backend
  `vc.volume` UDS action (0–200 scale) and the `/menu` panel +
  now-playing card (`volinc`/`voldec` buttons, `vc.volume` UDS);
  a core `/volume` command is a small follow-up.
- `/mix`, `/recognize`, `/scan`, `/sharescan`, `/rmcache`: no command
  is routed for any of them — but the UDS actions now exist
  (`mix.generate`, `audio.recognize` (AudD, env-gated),
  `library.scan`, `library.sharescan`, `cache.clear`); the remaining
  step is routing the commands, not building the actions.
- Download cancel (`pl:dl:cancel`): wired — the download body
  carries the core-minted `client_run_id`, the backend records it
  as the run's alias, and the button calls `download.cancel` for
  exactly that run (`download.cancel_chat` only as fallback for
  runs started without the alias). Downloads still run
  synchronously (no `async` flag); the progress message is edited
  in place (fetching → outcome).
- Inline `lib` / `del` modes return empty results (no library
  backend behind them yet — the code only reaches the search-results
  path `if a future library backend returns tracks`). The library
  actions exist (`library.scan` / `library.delete` UDS), but the
  inline path does not call them.
- Download cancel (`pl:dl:cancel`): the button is shown, and the
  `download.cancel` UDS action now exists (OD-3). Downloads still
  run synchronously (no `async` flag, no `DownloadReady` event —
  nothing emits one); the progress message is edited in place
  (fetching → outcome) and the final snapshot is fetched after the
  call returns. The remaining step is wiring `cbDl` to
  `download.cancel` (Q4), not a backend change.
- Spotify Hide-alerts button: not rendered — `ignored_by` stays 0,
  no ignore store or endpoint exists. Needs a `spotify.ignore`
  action or a `spotify.dislike` extension.
- `vc.lyrics` method mismatch: closed by the UDS transport — there
  are no HTTP methods anymore; `vc.lyrics` is one UDS action
  (`internal/lyrics` in the backend).
- Spotify `language` stays null and `features` is null when the
  deprecated audio-features endpoint 403s — the core DOES render the
  details card (`cbSpotify` → `spotifyDetailsText`, backend-go:spotify
  data) and hides the nulls itself.
- Granular download progress is yt-dlp / Soulseek only; other
  providers report phase transitions. The core renders what the
  IPC-4 payload gives and never estimates a percentage (it renders
  no live percentage today — the progress message is edited to the
  outcome only).
- Spotify companion surfaces (`/details`, `/analyze`): owned by the
  backend's `internal/spotify` (`spotify.details` /
  `spotify.analyze` UDS actions); the core routes all three verbs
  (`cbSpotify`: `dislike`, `details`, `analyze`) and renders the
  details/analyze cards in place.
- `/settings` download prefs (format / YouTube mode / template) are
  stored per user by the core but not sent to the backend — the
  contract HAS `download.prefs` (OD-3), but the core does not call it
  yet (same gap as the `/download-settings` row above).
- Private-bot notice: the string exists but no private-mode config
  exists in core-cpp, so `/start` shows the normal card.
- `/status` counts come from the backend library index; provider states are reported as unknown when the backend does not answer, never as ok.
- `/play` from replied-to media: implemented — core takes the `file_id` from `reply_to_message` (audio/document/voice/video_note) and plays it through the `vc.play_file` UDS action.
- `/speed` / `/bass` audio filter: applied — `vc.speed`/`vc.bass`
  store on the room and push the full DSP options to the running
  stream live (zero-restart); with no live stream the value applies
  from the next track's first frame and the reply says so.
- `/broadcast` errors file: implemented — failures
  go out as an `errors.txt` attachment via real Bot API `sendDocument`
  (multipart upload); inline list only if the upload itself fails.

## Port group C (2026-12-13, items 17-24)

- Soulseek scorer: over-cap copies (bit depth / sample rate above
  `MAX_BIT_DEPTH` / `MAX_SAMPLE_RATE_HZ`) are hard-excluded, same
  recording groups across track-number prefixes at equal duration,
  and a peer measured slow (default under 50 KB/s sustained,
  `SLSKD_SLOW_BPS`) is cancelled in slskd and switched, max 2
  switches per download.
- Check Again: lemonic tracks still processing now surface the
  not-available-yet card with the Check Again button.
- Chosen inline result: an article result sent from inline search
  is edited in place into the real audio file once downloaded
  (`editInlineMessageMedia`); failures leave the article + deep
  link untouched.
- MiniApp: discovery rails (trending / latest albums / top albums /
  artists from Deezer charts), album/artist page with queue-all,
  favorites, recently played, genre browse, and a per-room sleep
  timer that pauses playback at the deadline (persisted, re-armed
  on backend restart). API: `GET /api/discovery`,
  `GET /api/collections/{kind}/{id}`, `GET /api/genres[/{id}/tracks]`,
  `GET|POST /api/favorites`, `GET|POST /api/recent`,
  `GET|POST /api/sleep`.
- Chat toggles now applied: `paginate_purge_old` deletes the old
  search page while paging; `chat_music_download` off delivers a
  link card instead of the audio file in group chats.

## TODO1 group D (2026-12-14, optional surfaces)

| Command | Args | Who | Implements |
|---|---|---|---|
| `/lang` | `[en\|ar\|de\|es\|fr\|hi\|ja\|my\|pa\|pt\|ru\|tr\|zh]` | admin to set | 13 locales (NoxBeats set); core control replies localized, untranslated cards fall back to English |
| `/warn` `/warnings` `/resetwarn` | reply or `<id\|@user>` | admin | Parvati moderation; 3rd warn kicks |
| `/ban` `/unban` `/kick` `/promote` `/demote` | reply or target, ban optional duration `1h` | admin | TDLib `setChatMemberStatus` |
| `/pin` `/unpin` | reply | admin | TDLib pin/unpin |
| `/purge` | reply to first message | admin | batch delete reply→command range (≤500 ids) |
| `/welcome` | `on\|off\|preview\|set <text {user}>` | admin to change | new-member greeting |
| `/save` `/get` `/notes` `/clearnote` | `<name> [text]` | admin to save | notes; `#name` in group shows it |
| `/filter` `/filters` `/stopfilter` `/clearfilters` | `<keyword> <reply>` | admin to change | keyword auto-reply (plain text needs admin/privacy-off) |
| `/chatbot` `/gchatbot` `/resetbot` `/clearchat` | `on\|off` | admin in group | AI text chatbot (`ai.chat`, OpenAI-compat env chain AI_*/GROQ_*/OPENROUTER_*/OPENAI_*, 12-msg history, 2s cooldown); DM plain text / group mention-or-reply |
| `/inbox` | `[rotate\|off]` | E | feel-me anonymous person inbox link (`/start inbox_<nick>`) |
| `/votechat` | `here\|off` | admin | daslui thread voting: DM Spotify link → Accept/Decline card in voting chat/thread, first voter decides; `/id` shows thread id |
| `/antispam` | `on\|off` | sudo | >5 rate-limit denials/60s → blacklist (owner/sudo/chat-admin exempt) |
| `/skippage` | `<days>\|off` | E | rustify replay-window auto-skip verdict + real next-track attempt |
| `/magic` | `<playlist link\|id>\|off` | E | rustify play-once magic playlist removal |
| `/profanity` | `skip\|notify\|off` | E | rustify profanity mode |
| `/addwhitelist` `/rmwhitelist` `/listwhitelist` | `<word>` | E | profanity word whitelist |
| `/programme` (`/program`, `/podcast`) | `<query>` | E | Music163 NetEase DJ programme/podcast search |
| `/guest` | — | E | Music163 guest mode: Bot API guest queries do not reach the TDLib core; inline mode is the working equivalent |
| `/pause <dur>` `/mute <dur>` | `30s`/`5m`/`1h` | admin | timed auto-resume/auto-unmute revert |
| MiniApp chat | — | initData user | `POST /api/chat/{history,send,delete,react,read,members,ban,unban,dm}` → core `POST /v1/chat/<op>` (Parvati MiniApp chat/members/admin/DM); ban/unban need chat admin |
| Callback rate limit | — | — | identical tap <800ms dropped with toast; >20 taps/10s per user+domain dropped |

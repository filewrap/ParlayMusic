# Step 7 — source re-check ports (unification)

Date: 2026-12-09. Branch `unify/sources`, base `be531f8` (steps 0–6,
117 IPC actions). Upstream state re-verified 2026-12-09 via GitHub
API (pushed_at / license per repo below). Porting stays
re-implementation behind Parlay's IPC contract — no vendored code.

## 1. Phase 10 packages 2–3 (12 items) — all already present

Verified item by item against code + tests in this tree (landed in
earlier steps); nothing re-ported:

| Item | State in tree |
|---|---|
| P1 `/mix` | `onMix` → `mix.generate`, dispatcher tests |
| P2 thumbnails toggle on player card | `playerKeyboard` row + `pl:player:thumb` handler |
| P3 numeric `/volume <0-200>` | `onVolume` → `vc.volume`, tests incl. boundaries |
| P4 s-aliases | `splay/sskip/sstop/spause/sresume`, silent-success only |
| P5 `/recognize` | `onRecognize` → `audio.recognize`, honest unconfigured reply |
| R1 copy_text button kind | `InlineButton::copy`, TDLib + inline-result serialisation, Copy link on result cards |
| R2 default-thumbnail fallback | `PARLAY_DEFAULT_THUMBNAIL` config + fallback chain |
| R3 expandable blockquote queue list | `queueText` wraps up-next list |
| R4 italic Page N of M search footer | `searchPageFooterText` |
| R5 album/playlist Download N songs card | `pl:dl:go:<run_id>` |
| R6 Check Again retry | `pl:dl:retry:<run_id>` |
| R7 inline deep-link button | guest-keyboard shape on inline results |

Wired-action-but-unwired-command gaps (design §2.6):

- **Download cancel — already wired**: Cancel button →
  `download.cancel_chat` (per-chat form, because the core cannot
  know a run id mid-download); per-run `download.cancel` remains
  the IPC for known ids.
- **Library delete — already wired**: inline `del` flow →
  `library.delete`.
- **Download prefs — was NOT wired, fixed in step 7**: the
  `/download-settings` UI kept prefs only in the core store
  (`dlset:<user>`), so `download.prefs` in the backend never saw
  them and downloads ignored the user's format/YouTube/template
  choices. `cbDlset` and the template prompt now post
  `download.prefs` first; a backend refusal answers honestly and
  the local display cache is not updated.
- **`/autoplay` told to backend — already wired**: `onAutoplay`
  posts `chat.settings` `autoplay`, and the backend settings
  handler writes through to the room; the player-card toggle
  additionally posts `vc.autoplay`.

## 2. Invidious/Piped graft — done

`Parlay/src/parlay/media/public_sources.py` →
`backend-go/internal/resolver/public_sources.go`. Cookieless,
instance rotation, Invidious `local=true` proxying, best-bitrate
audio pick, relative-URL absolutisation. Differences from the
Python original, deliberate: **no built-in default instances**
(config-gated: `PARLAY_INVIDIOUS` / `PARLAY_PIPED`, comma-separated;
unset = source disabled and the YouTube chain is unchanged).
Placement: registered `public` source (`public:` / `invidious:` /
`piped:` query prefixes) and last fallback inside YouTube
Resolve/Search after native InnerTube and the PO-token yt-dlp
daemon. Tracks keep `source=youtube` + bare id. Tests use fake
HTTP servers (rotation, local=true, bitrate pick, live filtering,
disabled-without-config).

## 3. Source deltas

Upstream pushed_at (GitHub API, 2026-12-09): TgMusicBot
2026-12-08, YukkiMusic 2026-12-09, Music163bot-Go 2026-11-03,
Music163Api-Go 2026-11-16, eeegoloauq/music-bot 2026-12-08,
ParvatiMusic 2026-11-15, ntgcalls 2026-12-07, NoxBeats 2026-11-29.

- **TgMusicBot idle-download cleanup — ported, adapted.**
  `download.cleanup` IPC + hourly sweep + sudo `/cleanup
  [preview]` rich card with styled Preview/Clean-now buttons.
  Threshold `PARLAY_DOWNLOAD_IDLE_HOURS` (default 2, TgMusicBot's
  value; 0 disables the periodic sweep). Adaptation: completed
  downloads here are library-cache files, so library-indexed and
  live-run files are never deleted — only orphans (crash partials,
  cleared-index leftovers) are reclaimed.
- **TgMusicBot Spotify OGG repair — not taken.** Our Spotify audio
  comes from the YouTube ladder; no Spotify OGG file is ever
  produced, so there is nothing to repair. Revisit only if a
  direct Spotify audio path lands.
- **YukkiMusic session-string formats — not taken.** Those formats
  are MTProto auth-key strings for Pyrogram/Telethon-style
  clients. The assistant here is a TDLib session (its own database
  under the data dir); TDLib has no import path for a foreign
  auth-key string, so an import surface would be a fake. Assistant
  onboarding stays phone/code/2FA.
- **Music163 upload streaming — already present.** Core sends
  audio via TDLib `inputFileLocal` (streamed from disk, not loaded
  into memory).
- **Music163 anonymous-register — not taken.** Anonymous NetEase
  already works via the constant `MUSIC_A` cookie in the eapi
  client; what `RegisterAnonimous` grants beyond that is
  unverified, and promising lossless from it would be a guess.
  `NETEASE_MUSIC_U` remains the logged-in path.
- **Navidrome-bot /status, /cleanup — ported as ideas.**
  `/status` now shows the real cached-song count via new
  `library.stats` IPC (was hardcoded 0; per-chat/per-user counts
  do not exist in the index and stay honestly 0). `/cleanup` is
  the idle-download sweep above. `/chat`, Soulseek PM forwarding,
  on-demand shares: not taken — listen rooms + share links already
  cover the surface here.
- **ParvatiMusic Mini App re-check.** Parvati (Nov 11–15): 720p VC
  video, exact-id playback, profile cards, saved stickers,
  message actions, swipe-to-reply, typing indicator,
  groups/members + chat-admin APIs, per-group isolation, tunnel
  self-heal, identity required. Ours: 2D liquid-glass primary +
  3D room, listen rooms with members/roles/settings, search,
  queue, ML picks, initData auth. Small win ported: **exact-id
  queueing** — a tapped result now queues by `youtube_id` /
  canonical source URL / track id (`trackQuery`), never a fresh
  title search that can land on a different upload. Not taken:
  chat/stickers/swipe-reply/typing (no chat surface in our Mini
  App — rooms are playback, Telegram is the chat), 720p VC video
  (separate feature, not a small win).
- **ntgcalls — stay on patched 3.0.5 (decision locked).**
  Re-base assessment only: upstream v4.0.0-beta03–07 and
  `features/audio-bitrate` (Opus bitrate/stereo, 2026-11-14) may
  obsolete the local Opus patch, and TgMusicBot already runs
  v3.1.0-alpha01 with configurable bitrate. Re-basing means
  re-verifying the whole voice binding (enum values, callback
  shapes, external-frame PCM) against a beta — not a step-7-sized
  change, and live voice proof on 3.0.5 is still the open E2E
  item. Recommendation: re-base after E2E proof, diffing
  `ntg_opus_*` against upstream's bitrate API first; the local
  patch + rebuild script stay until then.

## 4. NoxBeats LICENSE — MIT

Verified via GitHub API 2026-12-09: `Badmunda05/NoxBeats`,
LICENSE created 2026-11-29, **MIT License**, copyright holder as
named in the file. The old "no license, ideas only" premise is
stale: MIT permits use/copy/modify with the copyright + permission
notice retained. Step 7 still took no NoxBeats code beyond ideas
(the copy_text mechanism was already in tree); any future direct
reuse must carry the MIT notice.

## 5. Ranker push cadence — single push surface policy

Gap from the step-6 merge: Compass delivers hourly at the top of
the hour and ML `RecReady` pushes hourly at :10, so a user opted
into both got two recommendation cards ten minutes apart.

Policy, implemented in `backend-go/internal/pushgate` and wired
into both brokers (ml broker gates `RecReady`, compass broker
gates `CompassDelivery`): **one recommendation push per user per
cooldown window** (default 45 min, `PARLAY_PUSH_COOLDOWN_MINUTES`,
0 disables). First push wins; the other surface's card is
suppressed and logged, never queued (next hour re-ranks from
fresh state). Compass suppression reports ok/not-blocked back to
ML so the user is not disabled. On-demand surfaces (`/mood`,
`/compass`, Mini App picks) are user-initiated and never gated.
State is in-memory; a backend restart resets the window (at worst
one extra push that hour). Known limitation: Compass exposures are
recorded ML-side before the gate verdict, so a suppressed hour
still burns those exposures.

## IPC

117 → 119 actions: `download.cleanup` (row 118), `library.stats`
(row 119). `contracts/ipc.json`, `contracts/uds-protocol.md`,
`cmd/backend/main_test.go` updated together.

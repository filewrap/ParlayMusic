# PO-token (YouTube) — wiring, pins, health, verification

Step 2 of the Parlay unification. This file is the one place that
states what the PO-token path is, what is pinned and why, and what
is still unverified. Do not upgrade any "unverified" below to a
claim without running `scripts/verify-po-token.sh` on a real host
and recording the output here.

## The path (as coded)

1. **Mint** — bgutil-ytdlp-pot-provider **2.0.2** sidecar.
   `POST /get_pot` with `content_binding=<video id>` and a WEB
   innertube context (bgutil mints web BotGuard tokens).
   Backend client: `services/backend-go/internal/pot`, per-video
   cache, 6 h TTL, refresh-once (`bypass_cache`) after a
   403 / `LOGIN_REQUIRED`.
2. **ANDROID_VR leg** — native InnerTube player call carries the
   token as `serviceIntegrityDimensions.poToken`
   (`resolver.fetchVideo`).
3. **yt-dlp leg** — extract pins `player_client=["android_vr"]`
   and the token rides as `android_vr.player+<token>`
   (`pot.FormatPlayer`, `scripts/yt_dlp_worker.py`). Downloads
   deliberately pin NO client: step 9 E2E (2026-12-09, VPS)
   proved forced mweb returns storyboard-only formats token or
   not, and forced android_vr stream URLs 403 past ~1 MiB,
   while yt-dlp's default cookieless client set (visionos HLS
   at the pinned version) downloads the full file.

A dead/unreachable sidecar degrades to tokenless resolves exactly
as before the sidecar existed. It never blocks startup or a
resolve. The token value is never logged or returned by any API.

## Where the sidecar runs

| Route | Sidecar | Backend reaches it via |
|---|---|---|
| Bare metal | `start.sh` runs the `build.sh`-built Node server on `127.0.0.1:4416` | `PARLAY_POT_URL`, default `http://127.0.0.1:4416` |
| Docker compose | `bgutil` service, image `brainicism/bgutil-ytdlp-pot-provider:2.0.2-node` (pinned; `-node` matches the bare-metal Node server path) | compose sets `PARLAY_POT_URL=http://bgutil:4416` on `backend-go` |

The provider is **unauthenticated**, so compose publishes **no
host port** for it (`expose` only, compose-network internal).
`backend-go` depends on it with `service_started`, not
`service_healthy`: a sick sidecar must degrade, not block boot.
The existing `slskd` service (profile `full`, opt-in) is unchanged.

## Pins

- **bgutil 2.0.2** everywhere: `build.sh` tag, compose image tag
  `2.0.2-node`. Bump both together, then re-run verification.
- **yt-dlp 2026.12.06** (`yt-dlp==2026.12.06`) everywhere it is
  installed: `install.sh` (enforced — an existing venv with a
  different version is reinstalled to the pin),
  `services/backend-go/Dockerfile`, and the README/INSTALL manual
  venv commands. Why pinned: yt-dlp changes player-client and
  PO-token behaviour between releases; an unpinned install makes
  "worked yesterday" undebuggable and silently changes which
  client presents the token. Bump deliberately: change the pin in
  all four places, run `scripts/verify-po-token.sh` on the VPS,
  record the result below.

## visitorData

**Not sent, on either leg.** No code evidence in this repo shows
it is required, so none was added. `po.status` reports
`visitor_data: "not_sent"`. If VPS verification shows the token
paths failing while tokenless also fails, visitorData (minting
bound to the same visitorData the player call sends) is a
candidate change — to be made from that evidence, not assumed.

## Acceptance: verified on the VPS (step 9 E2E, 2026-12-09)

`scripts/verify-po-token.sh` in the compose stack: mint OK
(124 chars), ANDROID_VR + poToken resolved and fetched 64 KiB
(HTTP 206), yt-dlp android_vr + `android_vr.player+token`
resolved format 251 and fetched 64 KiB (206). Baselines:
native ANDROID_VR tokenless also worked on this IP (that leg's
acceptance is consistent, not isolated); yt-dlp android_vr
tokenless had NO 251/140 audio URL, so on the yt-dlp leg the
token is what makes the format appear. `download.youtube`
then produced a real 7,045,581-byte mp3 through the daemon.
`po.status` reports `acceptance: "verified_vps_2026-12-09"`;
re-run the script after any pin bump before trusting it again.

Verify on the VPS (real resolves + real stream bytes, token
never printed, tokenless baselines included so the summary can
say whether acceptance was actually isolated):

```bash
./scripts/verify-po-token.sh                      # bare metal
VIDEO_ID=<11-char id> ./scripts/verify-po-token.sh
docker compose up -d bgutil backend-go            # compose route
docker compose run --rm --no-deps \
    -v "$PWD:/repo:ro" -e ROOT=/repo \
    -e POT_URL=http://bgutil:4416 \
    -e YTDLP_PYTHON=/app/scripts/yt-dlp-venv/bin/python \
    --entrypoint sh backend-go /repo/scripts/verify-po-token.sh
```

Exit 0 means both token paths resolved and fetched bytes. A
"PASS (not isolated)" summary means the tokenless baseline also
worked on that IP — consistent with acceptance, not proof of it.

## po.status health action

IPC action `po.status` (contracts/ipc.json, uds-protocol row 70),
no payload, no chat_id — a global engine fact. Response fields:
`sidecar_url`, `sidecar_reachable` (+ `sidecar_error`),
`cached_tokens`, `token_ttl_sec`, `newest_token_age_sec`,
`oldest_token_age_sec`, `last_mint_at` / `last_mint_age_sec` /
`last_mint_video_id`, `mint_successes`, `mint_failures`,
`last_mint_error(_at)`, `last_403_at` / `last_403_age_sec` /
`last_403_video_id` / `last_403_path` (`android_vr` |
`ytdlp_daemon`) / `last_403_kind` (`http_403` | `login_required`),
`forbidden_count`, `acceptance`, `visitor_data`. Ages are
seconds; `-1` (and omitted timestamps) mean "not yet this
process". A dead sidecar is a normal answer
(`sidecar_reachable: false`), never an action error. Counters are
per-process and reset on backend restart.

### How the core /status card consumes it (core UI: rich step)

Core change in this step: **none** (the rich-messages worker owns
core UI). When wiring `/status`, the core sends one `po.status`
request (empty payload, 10 s deadline — the sidecar probe inside
is bounded to 3 s) and renders one row in the status card, e.g.:

- reachable + a mint on record:
  `PO token · sidecar up · token 12m old · last 403 2h ago (android_vr)`
  — from `sidecar_reachable`, `newest_token_age_sec`
  (fall back to `last_mint_age_sec`), `last_403_age_sec` +
  `last_403_path`; omit the 403 clause when `last_403_age_sec`
  is `-1`.
- reachable, nothing minted yet (`last_mint_age_sec: -1`):
  `PO token · sidecar up · no token minted yet`.
- unreachable: `PO token · sidecar down — resolving tokenless`
  (+ `sidecar_error` in a details/collapsible, not the headline).

Do not render `acceptance` as a user-facing claim until the VPS
verification above has passed; it exists so the card *can* show
an honest "unverified" badge meanwhile if desired.

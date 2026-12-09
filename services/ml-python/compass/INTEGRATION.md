# Compass integration contract (unification step 5)

Compass is Parlay's NumPy BPR recommender (`ml/` in the Python repo),
ported whole into `services/ml-python/compass/` as a worker inside the
ml-python service. It holds **no Telegram token** and never sends to
Telegram. The backend-go broker (`services/backend-go/internal/compass`)
is its only client; core-cpp is the only Telegram talker.

```
Telegram ── core-cpp (/compass, +/- callbacks, inline "compass",
│            membership/activity intake, hourly DM rich card)
│            UDS compass.* / membership.* / activity.*
├── backend-go internal/compass (broker: consent, callback tokens,
│   feedback_outbox, membership_audit, vc_activity bbolt buckets)
│            UDS data/parlay-ml.sock (same envelope)
└── ml-python compass/ (BPR model, hourly chart→train→deliver,
    quiet hours, exposure-bound feedback; SQLite + .npz artifacts)
```

## For the ml-python top level

Do **not** reimplement Compass. **Wired in-process at the step 6
merge**: `main.py` constructs `CompassWorker.from_env()` (state
defaults under the shared data dir), `server.MlServer` routes every
`compass.*` action to `handle_action`, registers the delivery sink
only while the backend broker is connected, and forwards
`CompassDelivery` over the same socket. Backend side, the step-6
ml broker is the ONE ml-python client and also carries compass.*
(`compass.RegisterWithClient`); `CompassDelivery` routes to the
compass broker there. The two modes below remain the contract:

**In-process (live):**

```python
from compass import CompassWorker

worker = CompassWorker.from_env()          # env below
worker.set_event_sink(sink)                # async sink(event, data)
await worker.start()                       # hourly scheduler
# route every compass.* action:
data = await worker.handle_action(action, payload)   # raises CompassActionError
await worker.stop()
```

`sink("CompassDelivery", {...})` must forward the event to the backend
broker over the ml socket as `{type:"event", event:"CompassDelivery",
data:{...}}`. The broker/core answer with a `compass.delivery_result`
action, which the top level routes back into `handle_action` like any
other `compass.*` action. When no broker is connected, call
`worker.set_event_sink(None)` — the scheduler then skips delivery
without exposing picks or disabling users.

**Standalone:** `python -m compass` from `services/ml-python/` runs the
worker owning `COMPASS_SOCK` (default `data/parlay-ml.sock`) with the
length-prefixed JSON envelope. Debug/fallback only now that the top
level hosts Compass in-process; running both would fight over the
socket.

### Actions (payload → data)

| Action | Payload | Data |
|---|---|---|
| `compass.ping` | `{}` | `{service, model_version}` |
| `compass.prefs.set` | `{user_id, enabled, count?, quiet_start?, quiet_end?, timezone?}` | `{preference}` |
| `compass.prefs.get` | `{user_id}` | `{preference\|null}` |
| `compass.recommend` | `{user_id, limit?}` | `{items:[{id,title,source_url,score,reason,model_version}]}` — exposes items |
| `compass.feedback` | `{user_id, track_id, positive, event_id}` | `{accepted}` — exposure-bound, idempotent |
| `compass.event` | `{user_id, track_id, event_type, event_id, context?, track?{title,artist,source_url,tags,source}}` | `{accepted}` |
| `compass.track.ingest` | `{track_id, title, artist?, source_url?, tags?, source?, rights_note?}` | `{ok}` |
| `compass.reset` / `compass.delete` | `{user_id}` | `{ok}` (delete retrains + purges artifacts) |
| `compass.train` | `{}` | training metrics |
| `compass.status` | `{user_id?}` | `{model_version, preference?}` |
| `compass.delivery_result` | `{delivery_id, ok, blocked?}` | `{resolved}` |

Errors raise `CompassActionError(code, message)` with contract codes
(`bad_request`, `not_found`, `internal`); standalone mode serialises
them into the error envelope.

### Delivery event

`CompassDelivery {delivery_id, user_id, title, items}` — hourly, per
enabled non-paused user outside quiet hours. The broker checks DM
consent, mints owner-bound `+/-` callback tokens, emits the event to
core, core DMs the rich card (`rich_ui::compassCard`) and answers
`compass.delivery_result`. `blocked` (or `ok:false`) disables the user
— Parlay companion-bot semantics. No answer within
`COMPASS_DELIVERY_ACK_SEC` (default 120) keeps the user enabled: the
outcome is unknown, not a block.

### Shared feedback (no double-push)

One event stream feeds both rankers. The broker appends every accepted
feedback/play event to its bbolt `feedback_outbox` bucket
(`{seq, event_id, user_id, track_id, event_type, context, created_at}`,
append-only, canonical `<source>:<id>` track ids) **after** Compass
accepts it, and forwards the same event here. Parlay-ML (step 6)
consumes the outbox from its own persisted cursor
(`FeedbackEventsAfter` + `ml_meta` cursor, step 6 merge) but ONLY
the explicit +/- signals, forwarded as `ml.feedback` with the same
`event_id` (deduped in ml-python); play/click rows are not replayed
because playback reaches Parlay-ML once via `interaction.record`
(TrackStarted/Ended; room queue_add/force_play = compass.event
click/play + interaction RoomQueueAdd/RoomForcePlay). It must not
invent a second feedback path, and its pushes go through the
same core rich-card surface, so a user never gets Compass and
Parlay-ML picks as competing DMs from two senders. (Coordinating
*which* ranker pushes in a given hour is step-6 policy; the transport
and event stream are already single.)

Play ingestion: backend `vc.play` success (queued or started) records
`compass.event` `play` for the requester with track ingest — Parlay
`app._play_for_user` semantics. Room-action plays should call the
broker's `compass.event` IPC the same way (`origin` in context).

### Env

`COMPASS_DB_PATH` (default `data/compass.sqlite3`),
`COMPASS_MODEL_DIR` (`data/compass-models`), `COMPASS_SOCK`
(`data/parlay-ml.sock`, standalone), `COMPASS_CHART_REGION` (`US`),
`COMPASS_DELIVERY_ACK_SEC` (`120`), `YOUTUBE_API_KEY` (chart
discovery; absent = discovery inert, exactly as Parlay).
Broker side: `PARLAY_ML_SOCK` overrides `<data_dir>/parlay-ml.sock`.

Dependency: NumPy only (plus stdlib). No Telethon, no bot token.

## Persistence map (Parlay SQLite → unified)

| Parlay | Unified |
|---|---|
| `ml/store.py` tracks/preferences/events/exposures/jobs (SQLite) | stays SQLite in ml-python (`COMPASS_DB_PATH`) — ML owns catalog/model state |
| model `.npz` + `current.json` (0600) | unchanged, `COMPASS_MODEL_DIR` |
| `bot.py` `bot_dm_consent` | bbolt `compass_consent` |
| `bot.py` `bot_callbacks` | bbolt `compass_callbacks` (owner-bound, result-idempotent) |
| `membership` JSONL audit log (0600) | bbolt `membership_audit` (append-only; db file 0600 in 0700 dir) |
| `activity.py` activity table | bbolt `vc_activity` |
| — (new) | bbolt `feedback_outbox` shared stream |

## Port map (source → landing)

| Parlay source | Landing |
|---|---|
| `ml/model.py` HybridRanker BPR | `compass/model.py` (whole) |
| `ml/discovery.py` chart collector | `compass/discovery.py` (whole; track ids canonicalised to `youtube:<id>`) |
| `ml/store.py` CompassStore | `compass/store.py` (whole) |
| `ml/service.py` CompassService | `compass/service.py` (whole + preference/status reads, delivery-availability seam) |
| `bot.py` `/compass` 6 subcommands | core `onCompass` → broker `compass.prefs/suggestions/reset/delete` |
| `bot.py` feedback callbacks + `_BotState` | broker tokens + core `cbCompass` (`pl:compass:fb:<token>`, Danger/Success) |
| `bot.py` `deliver/_send_items` hourly DM | worker `CompassDelivery` → broker → core rich card DM → `compass.delivery_result` |
| `bot.py` `/start` consent | core `/start` DM → `compass.consent` |
| `bot.py` inline query (`room`) | listen-rooms step (step 4); Compass adds inline `compass` suggestions here |
| `bot.py` control/re-entry callbacks | listen-rooms step (room playback/re-entry) |
| `rooms/gateway.py` `/api/compass*` | broker IPC equivalents (`compass.suggestions/prefs op=set/feedback/reset/delete`) for the Mini App gateway to call |
| `app.py` play/room event ingestion | backend `vc.play` hook + `compass.event` IPC |
| `membership/events.py` | broker `membership.event` + audit row shape |
| `membership/watcher.py` | core assistant/bot `updateChatMember` + service messages (`main.cpp`) |
| `membership/notifier.py` | core owner rich card (`rich_ui::membershipCard`), never into the triggering chat |
| `membership/store.py` audit log | bbolt `membership_audit` |
| `activity.py` ActivityTracker | core assistant group-call intake + broker `activity.*` merge/notify-once/status_text + bbolt `vc_activity`; `/status` rich card |
| `tests/test_ml.py` | `compass/tests/test_compass.py` (unittest adaptation + worker tests) |

Known behaviour preserved on purpose: `/compass on|off` resets
count/quiet/timezone to defaults (Parlay called `set_preferences`
with defaults); `/compass count` checks neither private chat nor
consent; five dislikes pause until re-enable/reset; feedback binds
to an unhandled exposure exactly once.

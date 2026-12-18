# ml-python — Parlay-ML as a dedicated service (unification step 6)

NeuroSync recommender + the Gate + MCP, ported whole from Parlay-ML
(56 files) as the third process of the unified stack
(DESIGN-UNIFY §2.5/§6/§8 step 6).

## Topology

```
core-cpp ──UDS── backend-go ──UDS data/parlay-ml.sock── ml-python
                     │  sole client/broker                 │
                     └── interaction outbox (bbolt)        ├─ scheduler (7 staggered jobs)
                                                           ├─ SQLite ×8 under data/ml/store
                                                           └─ checkpoints data/ml/checkpoints
```

- Same length-prefixed JSON envelope as core↔backend
  (`contracts/uds-protocol.md`): request/response/event frames.
- **No Telegram token in ML.** Pushes leave as `RecReady` /
  `CompanionMessage` / `MlListenDone` events; backend-go re-emits
  them to core-cpp, which renders rich cards with styled buttons.
- Core never talks to ML directly; `ml.*` IPC actions proxy through
  backend-go. ML down ⇒ `engine_unavailable`, playback unaffected.
- MCP (`mcp_server.py`) is a thin proxy to the same socket, falling
  back to an in-process promoted pipeline only if the daemon is down.
- `compass/` (sibling package, its own step) shares this process
  image and the feedback stream below; this step owns the top level.

## Inbound API (backend → ML)

| Action | Payload |
|---|---|
| `interaction.record` | `{events:[{event_id, kind:TrackStarted\|TrackAdvanced\|TrackEnded, chat_id, requested_by, track, completion_pct?, position_sec, duration_sec, end_reason: natural\|skip\|stop\|loop_replay\|autoplay_pick\|queue_remove, started_at, play_source}]}` — deduped by `event_id`; only `TrackEnded` writes a listen (completion from position/duration; loop replays capped at partial; radio/live neutral) |
| `catalog.upsert` | `{tracks:[Track]}` — catalog truth (`origin=backend`) |
| `ml.recommend` | `{user_id, chat_id?, mood?, top_k?, exclude_ids?}` → `{session_id, items:[{track, rank, final_score, why_text, drivers}]}` |
| `ml.feedback` | shared feedback format below |
| `ml.prefs` | `{user_id, action:get\|never\|anchor\|adventurous\|push_opt_in\|digest_opt_in, track_id?, level?, enabled?}` |
| `ml.why` / `ml.dossier` / `ml.feel_like` / `ml.listen_to` / `ml.status` / `ml.digest` / `ml.journal` / `ml.heard_library` / `ml.agent_brief` | companion + Gate surface |

Canonical track identity is `<source>:<id>` (`identity.py`); legacy
bare YouTube `song_id`s migrate to `youtube:<id>` at bootstrap across
catalog/history/feedback/recs/bandit/embeddings/audio/ledger.
Seed rows (`owner_*`, `preview:*`, `synthetic:*`) are `seed_only`:
they train taste, never get recommended.

## Shared feedback event format (ML + Compass)

One stream feeds both rankers; dedup by `event_id` on both sides:

```json
{"event_id": "…", "user_id": 123, "chat_id": -1001,
 "track_id": "youtube:dQw4w9WgXcQ", "signal": 1,
 "session_id": "…", "source": "ml|compass|core", "ts": 1730000000.0}
```

## Scheduler (7 staggered jobs, unchanged cadence)

`:00` feed_refresh (discovery scrape) · `:10` rec_push (opted-in
users only, RecReady events; weekly digest rides this job on the
digest weekday) · `:30` light_train · `02:00` audio_listen ·
`03:00` deep_train · `03:30` feed_deep (discovery) · `04:00`
catalog_clean (+ checkpoint pruning). Scrape is discovery only:
`origin=discovery` rows must be validated/hydrated by backend-go
before queueing; catalog truth is `catalog.upsert`.
`PARLAY_ML_DISCOVERY=0` disables scrape jobs.

## Config (env)

`PARLAY_DATA_DIR` (stack data root; ML state under `ml/`, socket
`parlay-ml.sock`), `PARLAY_ML_DATA_DIR`, `PARLAY_ML_SOCKET`,
`PARLAY_OWNER_ID`, `PARLAY_ML_ANCHOR_SONG_ID` (canonical, real
track), `PARLAY_ML_PUSH_MINUTE`, `PARLAY_ML_DIGEST_WEEKDAY`,
`PARLAY_ML_CHECKPOINT_KEEP`, `YTDLP_BIN`, `FFMPEG_BIN`,
`AUDIO_COOKIES`, `AUDIO_TRACKS_PER_NIGHT`,
`PARLAY_ML_APIYT_CORE` (opt-in apiyt module path; unset = disabled).

## Correctness fixes vs Parlay-ML (not carried over)

- Serving loads the **registry-promoted** checkpoint version only
  (`load_promoted`); promotion/rollback are real. Light runs carry
  deep artifacts + blender weights forward. Blender weights are
  versioned in the PK.
- Blender negatives are real negatives (user's negative rows, else
  sampled non-positives); all 12 features computed by one shared
  `build_features()` in training and serving (bandit = posterior
  mean, freshness ≠ recency, repeat_pen real).
- NDCG ideal-DCG from the full relevant set.
- FeatureMF cold songs score from catalog feature embeddings;
  unknown-feature songs score 0, never hash noise.
- Synthetic/owner seed rows excluded from recommendations; no
  auto-synthetic seeding of production DBs.
- No hardcoded `/tmp/apiyt-real` or `/home/ubuntu/...` paths.
- Checkpoint pruning (prod+staging+last N per model).
- Selftests run on temp DBs (`PARLAY_DATA_DIR` under `/tmp`).

## Tests

```sh
python -m pytest tests/ -q        # unit: identity, NDCG, blender
                                  # parity, FeatureMF cold, service
                                  # inbound API on temp DBs
python audio_selftest.py          # ears (temp DBs)
python ops_selftest.py            # ops + MCP handshake (temp DBs)
```

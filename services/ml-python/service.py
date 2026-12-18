"""service.py — ML inbound API + events out (unification step 6).

backend-go is the sole client (UDS, see server.py). Core never talks
to ML directly and ML holds no Telegram token: recommendation pushes
and companion messages leave as events (RecReady / CompanionMessage /
MlListenDone) that backend-go re-emits to core-cpp, which renders
rich cards.

Shared feedback event format (Compass in services/ml-python/compass/
consumes the SAME stream — one feedback shape for both rankers):

    {"event_id": str,            # idempotency key, deduped both sides
     "user_id": int, "chat_id": int,
     "track_id": "<source>:<id>",  # canonical identity (identity.py)
     "signal": 1 | -1,
     "session_id": str,          # rec session that produced the pick
     "source": "ml" | "compass" | "core",
     "ts": float}                # unix seconds
"""

from __future__ import annotations

import datetime
import json
import logging
import time
import uuid

from config import DB_CATALOG, DB_FEEDBACK, DB_HISTORY
from core.database import claim_event, get_conn
from identity import canonical_id, canonical_track_id, is_playable_id, is_seed_id, split_canonical

logger = logging.getLogger("parlay.ml.service")


class MlError(Exception):
    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code = code
        self.message = message


def _now() -> float:
    return time.time()


class MLService:
    """Dispatch table for ML-side actions (contracts/ipc.json ml.* +
    backend-internal interaction.record / catalog.upsert)."""

    def __init__(self, pipeline=None, trainer=None, event_sink=None):
        self.pipeline = pipeline
        self.trainer = trainer
        self._event_sink = event_sink  # fn(event_name, data_dict)
        self.started_at = _now()

    def set_event_sink(self, sink) -> None:
        self._event_sink = sink

    def emit(self, event: str, data: dict) -> bool:
        if self._event_sink is None:
            logger.info("event %s (no backend connected): %s", event, str(data)[:200])
            return False
        try:
            self._event_sink(event, data)
            return True
        except Exception as e:
            logger.warning("emit %s failed: %s", event, e)
            return False

    # ── dispatch ──────────────────────────────────────────────
    def dispatch(self, action: str, payload: dict) -> dict:
        payload = payload or {}
        fn = {
            "ml.ping": self.ping,
            "ping": self.ping,
            "ml.status": self.status,
            "ml.recommend": self.recommend,
            "ml.feedback": self.feedback,
            "ml.prefs": self.prefs,
            "ml.why": self.why,
            "ml.dossier": self.dossier,
            "ml.feel_like": self.feel_like,
            "ml.listen_to": self.listen_to,
            "ml.heard_library": self.heard_library,
            "ml.agent_brief": self.agent_brief,
            "ml.digest": self.digest,
            "ml.journal": self.journal,
            "interaction.record": self.interaction_record,
            "catalog.upsert": self.catalog_upsert,
            "user.seen": self.user_seen,
        }.get(action)
        if fn is None:
            raise MlError("not_found", f"unknown ml action {action}")
        return fn(payload)

    # ── health / status ───────────────────────────────────────
    def ping(self, payload: dict) -> dict:
        return {"ok": True, "service": "ml-python", "version": "1.0.0",
                "uptime_s": round(_now() - self.started_at, 1)}

    def status(self, payload: dict) -> dict:
        from ops.status import status as _status
        out = _status()
        out["service"] = "ml-python"
        out["pipeline"] = self.pipeline is not None
        return out

    # ── catalog ───────────────────────────────────────────────
    def catalog_upsert(self, payload: dict) -> dict:
        tracks = payload.get("tracks") or ([payload["track"]] if payload.get("track") else [])
        n = 0
        for t in tracks:
            if self._upsert_track(t, origin="backend"):
                n += 1
        return {"upserted": n}

    def _upsert_track(self, track: dict, origin: str = "backend") -> str:
        if not isinstance(track, dict):
            return ""
        sid = canonical_track_id(track)
        if not sid or is_seed_id(sid):
            return ""
        src, native = split_canonical(sid)
        title = str(track.get("title") or "")
        artist = str(track.get("artist") or track.get("uploader") or "")
        now = _now()
        with get_conn(DB_CATALOG) as conn:
            conn.execute("""
            INSERT INTO songs (song_id, title, channel, artist, duration,
                view_count, thumbnail_url, yt_url, url, genre_code,
                language_code, energy_score, first_seen, last_seen,
                times_fetched, source, native_id, origin, seed_only)
            VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?,?,0)
            ON CONFLICT(song_id) DO UPDATE SET
                title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE title END,
                channel=CASE WHEN excluded.channel<>'' THEN excluded.channel ELSE channel END,
                artist=CASE WHEN excluded.artist<>'' THEN excluded.artist ELSE artist END,
                duration=CASE WHEN excluded.duration>0 THEN excluded.duration ELSE duration END,
                view_count=MAX(excluded.view_count, view_count),
                thumbnail_url=CASE WHEN excluded.thumbnail_url<>'' THEN excluded.thumbnail_url ELSE thumbnail_url END,
                yt_url=CASE WHEN excluded.yt_url<>'' THEN excluded.yt_url ELSE yt_url END,
                url=CASE WHEN excluded.url<>'' THEN excluded.url ELSE url END,
                last_seen=excluded.last_seen,
                origin=CASE WHEN excluded.origin='backend' THEN 'backend' ELSE origin END,
                seed_only=0
            """, (sid, title, artist, artist,
                  int(track.get("duration_sec") or track.get("duration") or 0),
                  int(track.get("views") or track.get("view_count") or 0),
                  str(track.get("thumbnail") or track.get("thumbnail_url") or ""),
                  str(track.get("url") or "") if src == "youtube" else "",
                  str(track.get("url") or ""),
                  int(track.get("genre_code") or 20),
                  int(track.get("language_code") or 0),
                  float(track.get("energy_score") or 0.5),
                  now, now, src, native, origin))
        return sid

    # ── interactions (playback firehose) ──────────────────────
    def _seen(self, event_id: str, kind: str) -> bool:
        """Honor receipts emitted by older releases; new receipts follow commit."""
        if not event_id:
            return False
        with get_conn(DB_CATALOG) as conn:
            return conn.execute("SELECT 1 FROM ml_events_seen WHERE event_id=?",
                                (event_id,)).fetchone() is not None

    def _complete(self, event_id, kind):
        if not event_id:
            return True
        with get_conn(DB_CATALOG) as conn:
            return conn.execute(
                "INSERT OR IGNORE INTO ml_events_seen(event_id, kind, received_at) VALUES (?,?,?)",
                (event_id, kind, _now())).rowcount == 1

    def interaction_record(self, payload: dict) -> dict:
        events = payload.get("events") or [payload]
        applied = duplicates = 0
        for ev in events:
            if self._interaction_one(ev):
                applied += 1
            else:
                duplicates += 1
        return {"applied": applied, "duplicates": duplicates}

    def _interaction_one(self, ev: dict) -> bool:
        kind = str(ev.get("kind") or ev.get("type") or ev.get("event") or "")
        kind = {"started": "TrackStarted", "advanced": "TrackAdvanced",
                "ended": "TrackEnded"}.get(kind.lower(), kind)
        event_id = str(ev.get("event_id") or "")
        if self._seen(event_id, kind):
            return False
        track = ev.get("track") or {}
        sid = canonical_track_id(track) if track else canonical_id(
            str(ev.get("track_id") or ev.get("song_id") or ""),
            source=str(ev.get("source") or ""))
        if track:
            self._upsert_track(track, origin="backend")
        user_id = int(ev.get("requested_by") or ev.get("user_id") or 0)
        chat_id = int(ev.get("chat_id") or 0)
        with get_conn(DB_CATALOG) as conn:
            conn.execute(
                "INSERT OR IGNORE INTO interaction_log "
                "(event_id, kind, user_id, chat_id, song_id, payload_json, received_at) "
                "VALUES (?,?,?,?,?,?,?)",
                (event_id or uuid.uuid4().hex, kind, user_id, chat_id, sid,
                 json.dumps(ev, default=str)[:8000], _now()))
        if kind in ("TrackStarted", "TrackAdvanced"):
            # Catalog truth + log only; the listen row lands on Ended
            # with completion, so a start never mints fake confidence.
            if user_id:
                self._touch_user(user_id, chat_id)
            return self._complete(event_id, kind)
        if kind != "TrackEnded":
            return self._complete(event_id, kind)  # logged; unknown kinds are forward-compatible
        # TrackEnded → listens row (the training signal).
        duration = float(ev.get("duration_sec") or (track.get("duration_sec") if track else 0) or 0)
        position = float(ev.get("position_sec") or 0)
        completion = ev.get("completion_pct")
        if completion is None:
            completion = (position / duration) if duration > 0 else None
        reason = str(ev.get("end_reason") or ev.get("reason") or "natural")
        if completion is None:
            # Radio/live (duration 0): neutral partial, never full.
            completion = 0.5
        completion = max(0.0, min(1.0, float(completion)))
        if reason == "loop_replay":
            # A loop restart is not a fresh full play.
            completion = min(completion, 0.79)
        started = float(ev.get("started_at") or (_now() - max(position, 0)))
        when = datetime.datetime.fromtimestamp(started)
        genre = 20
        if sid:
            with get_conn(DB_CATALOG) as conn:
                row = conn.execute(
                    "SELECT genre_code FROM songs WHERE song_id=?", (sid,)).fetchone()
                if row:
                    genre = int(row["genre_code"] or 20)
        if user_id and sid and not is_seed_id(sid):
            with get_conn(DB_HISTORY) as conn:
                if not claim_event(conn, event_id):
                    return False
                conn.execute("""
                INSERT INTO listens (user_id, song_id, started_at, duration_played,
                    completion_pct, source, context_genre, context_hour, context_dow,
                    chat_id, requested_by, end_reason, position_sec, duration_sec, event_id)
                VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
                """, (user_id, sid, started, position, completion,
                      str(ev.get("play_source") or ev.get("source_kind") or "manual"),
                      genre, when.hour, when.weekday(), chat_id, user_id,
                      reason, position, duration, event_id))
            try:
                from companion.commands import record_journal_day
                record_journal_day(user_id, plays=1, likes=0, genre=genre)
            except Exception:
                pass
            self._touch_user(user_id, chat_id)
        return self._complete(event_id, kind)

    def _touch_user(self, user_id: int, chat_id: int = 0) -> None:
        with get_conn(DB_CATALOG) as conn:
            conn.execute("""
            INSERT INTO companion_prefs (user_id, blacklist_json, anchor_song_id,
                adventurous, updated_at, chat_id)
            VALUES (?, '[]', '', 0.3, ?, ?)
            ON CONFLICT(user_id) DO UPDATE SET
                chat_id=CASE WHEN excluded.chat_id<>0 THEN excluded.chat_id ELSE chat_id END
            """, (int(user_id), _now(), int(chat_id or 0)))

    def user_seen(self, payload: dict) -> dict:
        user_id = int(payload.get("user_id") or 0)
        if not user_id:
            raise MlError("bad_request", "user_id is required")
        self._touch_user(user_id, int(payload.get("chat_id") or 0))
        return {"user_id": user_id}

    # ── recommend / feedback ──────────────────────────────────
    def recommend(self, payload: dict) -> dict:
        user_id = int(payload.get("user_id") or 0)
        if not user_id:
            raise MlError("bad_request", "user_id is required")
        if self.pipeline is None:
            raise MlError("engine_unavailable", "ml pipeline not initialised")
        top_k = max(1, min(50, int(payload.get("top_k") or 10)))
        exclude = {canonical_id(str(x)) for x in (payload.get("exclude_ids") or [])}
        recs = self.pipeline.recommend(
            user_id, top_k=top_k + len(exclude),
            mood=str(payload.get("mood") or ""))
        items = []
        for r in recs:
            sid = canonical_id(str(r.get("song_id") or ""))
            if sid in exclude or not is_playable_id(sid):
                continue
            why = r.get("why") or {}
            items.append({
                "track": self._track_dict(sid, r),
                "rank": len(items) + 1,
                "final_score": r.get("final_score", 0),
                "why_text": why.get("why_text", ""),
                "drivers": why.get("drivers", []),
                "why": why,
            })
            if len(items) >= top_k:
                break
        session_id = recs[0].get("session_id", "") if recs else ""
        return {"session_id": session_id, "items": items}

    def _track_dict(self, sid: str, rec: dict | None = None) -> dict:
        rec = rec or {}
        row = {}
        with get_conn(DB_CATALOG) as conn:
            r = conn.execute("SELECT * FROM songs WHERE song_id=?", (sid,)).fetchone()
            if r:
                row = dict(r)
        src, native = split_canonical(sid)
        return {
            "id": sid, "track_id": sid, "source": src, "native_id": native,
            "title": row.get("title") or rec.get("title", ""),
            "artist": row.get("artist") or row.get("channel") or rec.get("channel", ""),
            "duration_sec": int(row.get("duration") or 0),
            "url": row.get("url") or row.get("yt_url") or rec.get("yt_url", ""),
            "thumbnail": row.get("thumbnail_url") or rec.get("thumbnail", ""),
            "origin": row.get("origin") or "discovery",
        }

    def feedback(self, payload: dict) -> dict:
        user_id = int(payload.get("user_id") or 0)
        sid = canonical_id(str(payload.get("track_id") or payload.get("song_id") or ""))
        signal = int(payload.get("signal") or 0)
        if not user_id or not sid or signal not in (1, -1):
            raise MlError("bad_request", "user_id, track_id and signal (+1|-1) are required")
        event_id = str(payload.get("event_id") or "")
        if self._seen(event_id, "feedback"):
            return {"status": "duplicate", "track_id": sid, "signal": signal}
        if self.pipeline is not None:
            out = self.pipeline.record_feedback(
                user_id, sid, signal, session_id=payload.get("session_id") or None,
                event_id=event_id, chat_id=int(payload.get("chat_id") or 0))
            if out.get("status") == "duplicate":
                return {**out, "track_id":sid}
        else:
            with get_conn(DB_FEEDBACK) as conn:
                if not claim_event(conn, event_id):
                    return {"status": "duplicate", "track_id": sid, "signal": signal}
                conn.execute(
                    "INSERT INTO feedback (user_id, song_id, rec_session_id, signal, "
                    "created_at, chat_id, event_id) VALUES (?,?,?,?,?,?,?)",
                    (user_id, sid, payload.get("session_id"), signal, _now(),
                     int(payload.get("chat_id") or 0), event_id))
            out = {"status": "recorded", "signal": signal, "dislike_count": 0,
                   "auto_disabled": False}
        if signal > 0:
            try:
                from companion.commands import record_journal_day
                record_journal_day(user_id, plays=0, likes=1)
            except Exception:
                pass
        self._complete(event_id, "feedback")
        out = dict(out)
        out["status"] = "recorded"
        out["track_id"] = sid
        # Shared feedback stream (Compass consumes the same shape).
        out["feedback_event"] = {
            "event_id": event_id, "user_id": user_id,
            "chat_id": int(payload.get("chat_id") or 0), "track_id": sid,
            "signal": signal, "session_id": payload.get("session_id") or "",
            "source": str(payload.get("source") or "ml"), "ts": _now(),
        }
        return out

    # ── prefs / companion ─────────────────────────────────────
    def prefs(self, payload: dict) -> dict:
        from companion.commands import cmd_adventurous, cmd_anchor, cmd_never, get_prefs
        user_id = int(payload.get("user_id") or 0)
        if not user_id:
            raise MlError("bad_request", "user_id is required")
        action = str(payload.get("action") or "get")
        sid = canonical_id(str(payload.get("track_id") or payload.get("song_id") or ""))
        if action == "get":
            pass
        elif action == "never":
            if not sid:
                raise MlError("bad_request", "track_id is required for never")
            cmd_never(user_id, sid)
        elif action == "anchor":
            if sid:
                # Anchor must resolve to a real, playable catalog track.
                with get_conn(DB_CATALOG) as conn:
                    row = conn.execute(
                        "SELECT seed_only FROM songs WHERE song_id=?", (sid,)).fetchone()
                if not row or row["seed_only"] or not is_playable_id(sid):
                    raise MlError("not_found", f"anchor track {sid} is not a playable catalog track")
            cmd_anchor(user_id, sid)
        elif action == "adventurous":
            cmd_adventurous(user_id, int(payload.get("level") or 0))
        elif action in ("push_opt_in", "digest_opt_in"):
            col = "push_opt_in" if action == "push_opt_in" else "digest_opt_in"
            self._touch_user(user_id, int(payload.get("chat_id") or 0))
            with get_conn(DB_CATALOG) as conn:
                conn.execute(
                    f"UPDATE companion_prefs SET {col}=? WHERE user_id=?",
                    (1 if payload.get("enabled", True) else 0, user_id))
        else:
            raise MlError("bad_request", f"unknown prefs action {action}")
        out = get_prefs(user_id)
        with get_conn(DB_CATALOG) as conn:
            row = conn.execute(
                "SELECT push_opt_in, digest_opt_in, chat_id FROM companion_prefs "
                "WHERE user_id=?", (user_id,)).fetchone()
        out.update({
            "user_id": user_id,
            "push_opt_in": bool(row["push_opt_in"]) if row else False,
            "digest_opt_in": bool(row["digest_opt_in"]) if row else False,
            "chat_id": int(row["chat_id"] or 0) if row else 0,
        })
        return out

    def why(self, payload: dict) -> dict:
        user_id = int(payload.get("user_id") or 0)
        sid = canonical_id(str(payload.get("track_id") or payload.get("song_id") or ""))
        if not sid:
            raise MlError("bad_request", "track_id is required")
        from companion.commands import why_in_words
        from core.database import DB_RECS
        why, title = {}, ""
        with get_conn(DB_CATALOG) as conn:
            row = conn.execute("SELECT title FROM songs WHERE song_id=?", (sid,)).fetchone()
            title = row["title"] if row else ""
        with get_conn(DB_RECS) as conn:
            row = conn.execute(
                "SELECT i.why_top10 FROM rec_items i "
                "JOIN recommendation_sessions s ON s.session_id=i.session_id "
                "WHERE i.song_id=? AND (?=0 OR s.user_id=?) "
                "ORDER BY s.created_at DESC LIMIT 1", (sid, user_id, user_id)).fetchone()
            if row:
                try:
                    why = json.loads(row["why_top10"] or "{}")
                except Exception:
                    why = {}
        return {"track_id": sid, "title": title,
                "why_text": why.get("why_text") or why_in_words(why, title),
                "drivers": why.get("drivers", []), "why": why}

    def dossier(self, payload: dict) -> dict:
        sid = canonical_id(str(payload.get("track_id") or payload.get("song_id") or ""))
        if not sid:
            raise MlError("bad_request", "track_id is required")
        from gate.api import dossier as _dossier
        out = _dossier(sid)
        out["track"] = self._track_dict(sid)
        return out

    def feel_like(self, payload: dict) -> dict:
        from gate.api import feel_like as _feel
        sid = canonical_id(str(payload.get("track_id") or payload.get("song_id") or ""))
        items = _feel(song_id=sid, mood=str(payload.get("mood") or ""),
                      limit=max(1, min(50, int(payload.get("limit") or 5))))
        for it in items:
            it["track"] = self._track_dict(canonical_id(it.get("song_id", "")))
        return {"items": items}

    def listen_to(self, payload: dict) -> dict:
        title = str(payload.get("title") or "")
        if not title:
            raise MlError("bad_request", "title is required")
        from gate.api import listen_to as _listen
        out = _listen(title, str(payload.get("artist") or ""))
        if out.get("song_id"):
            out["song_id"] = canonical_id(str(out["song_id"]))
            out["track_id"] = out["song_id"]
        # Async callers (backend proxy) get the completion as an event.
        self.emit("MlListenDone", {"user_id": int(payload.get("user_id") or 0),
                                   "chat_id": int(payload.get("chat_id") or 0),
                                   "result": out})
        return out

    def heard_library(self, payload: dict) -> dict:
        from gate.api import heard_library as _lib
        return {"items": _lib()}

    def agent_brief(self, payload: dict) -> dict:
        from gate.api import agent_brief as _brief
        return {"brief": _brief()}

    def digest(self, payload: dict) -> dict:
        from companion.commands import streak_days, weekly_digest
        user_id = int(payload.get("user_id") or 0)
        if not user_id:
            raise MlError("bad_request", "user_id is required")
        return {"user_id": user_id, "text": weekly_digest(user_id),
                "streak_days": streak_days(user_id)}

    def journal(self, payload: dict) -> dict:
        from companion.commands import streak_days
        user_id = int(payload.get("user_id") or 0)
        if not user_id:
            raise MlError("bad_request", "user_id is required")
        with get_conn(DB_CATALOG) as conn:
            rows = conn.execute(
                "SELECT day, plays, likes, top_genre FROM listening_journal "
                "WHERE user_id=? ORDER BY day DESC LIMIT 30", (user_id,)).fetchall()
        return {"user_id": user_id, "streak_days": streak_days(user_id),
                "days": [dict(r) for r in rows]}

    # ── events out (scheduler) ────────────────────────────────
    def opted_in_users(self, kind: str = "push") -> list[dict]:
        col = "push_opt_in" if kind == "push" else "digest_opt_in"
        with get_conn(DB_CATALOG) as conn:
            rows = conn.execute(
                f"SELECT user_id, chat_id FROM companion_prefs WHERE {col}=1").fetchall()
        return [{"user_id": int(r["user_id"]), "chat_id": int(r["chat_id"] or 0)}
                for r in rows]

    def push_recommendations(self, user_id: int, chat_id: int = 0) -> dict:
        """Hourly rec push: RecReady event, never a Telegram send."""
        out = self.recommend({"user_id": user_id, "chat_id": chat_id, "top_k": 10})
        if out["items"]:
            self.emit("RecReady", {"user_id": user_id, "chat_id": chat_id,
                                   "session_id": out["session_id"],
                                   "items": out["items"]})
        return out

    def push_digest(self, user_id: int, chat_id: int = 0) -> dict:
        out = self.digest({"user_id": user_id})
        self.emit("CompanionMessage", {"user_id": user_id, "chat_id": chat_id,
                                       "kind": "digest", "text": out["text"]})
        return out

    def push_companion(self, user_id: int, chat_id: int, kind: str, text: str) -> None:
        self.emit("CompanionMessage", {"user_id": user_id, "chat_id": chat_id,
                                       "kind": kind, "text": text})

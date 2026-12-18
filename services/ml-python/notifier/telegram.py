"""notifier/telegram.py — REWIRED: no Telegram in ML (step 6).

Historically this sent Top-10 pushes via the Bot API with a token
inside ML. In the unified stack ML holds no Telegram token: pushes
are RecReady events to backend-go, which re-emits them to core-cpp
for rich-card rendering with styled +/- buttons. The module keeps
its old entry-point name so scheduler wiring stays recognisable.
"""

import logging

logger = logging.getLogger("parlay.notifier.events")

_sink = None  # fn(event, data), set by main via register_sink


def register_sink(sink) -> None:
    global _sink
    _sink = sink


def build_rec_ready(user_id: int, recs: list[dict], chat_id: int = 0) -> dict:
    return {
        "user_id": int(user_id), "chat_id": int(chat_id or 0),
        "session_id": recs[0].get("session_id", "") if recs else "",
        "items": [{
            "track": {"id": r.get("song_id", ""), "title": r.get("title", ""),
                      "artist": r.get("artist") or r.get("channel", ""),
                      "url": r.get("url") or r.get("yt_url", ""),
                      "thumbnail": r.get("thumbnail", ""),
                      "source": r.get("source", "youtube"),
                      "origin": r.get("origin", "discovery")},
            "rank": r.get("rank", 0), "final_score": r.get("final_score", 0),
            "why_text": (r.get("why") or {}).get("why_text", ""),
            "drivers": (r.get("why") or {}).get("drivers", []),
        } for r in recs],
    }


async def push_recommendations(user_id: int, recs: list[dict],
                               chat_id: int = 0) -> None:
    """Emit RecReady via the registered sink (backend-go broker)."""
    if not recs:
        return
    data = build_rec_ready(user_id, recs, chat_id)
    if _sink is None:
        logger.info("RecReady for user %s (%d items) — no backend "
                    "connected, dropped", user_id, len(recs))
        return
    _sink("RecReady", data)
    try:
        from config import DB_RECS
        from core.database import get_conn
        with get_conn(DB_RECS) as conn:
            conn.execute(
                "UPDATE recommendation_sessions SET status='sent' WHERE session_id=?",
                (data["session_id"],))
    except Exception as e:
        logger.warning("mark session sent failed: %s", e)

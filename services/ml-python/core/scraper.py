"""Legacy feed jobs are retired. Never scrape YouTube or seed training with its chart data.
Historical catalog rows are preserved. Authorized library imports remain available.
"""
import logging
from datetime import datetime, timezone
import time
from config import FEED_SNAPSHOT_RETENTION_DAYS
from core.database import get_conn, DB_FEED, DB_CATALOG
from core.bloom import get_bloom
logger = logging.getLogger(__name__)

def rebuild_bloom_from_catalog() -> int:
    """Bloom dedup survives restart: seed it from the catalog."""
    bloom = get_bloom()
    n = 0
    try:
        with get_conn(DB_CATALOG) as conn:
            for r in conn.execute("SELECT song_id FROM songs").fetchall():
                bloom.add(r["song_id"])
                n += 1
    except Exception:
        pass
    return n


async def scrape_yt_feed():
    logger.info("Skipping retired YouTube feed scraper; use authorized catalog imports")
    return []

async def scrape_deep_feed(seed_catalog_titles=None):
    logger.info("Skipping retired deep YouTube feed scraper")
    return []

def prune_old_feed_snapshots(retention_days: int = FEED_SNAPSHOT_RETENTION_DAYS,
                               dry_run: bool = False) -> int:
    """Snapshot retention: 7 days of feed_songs, vacuum catalog weekly."""
    cutoff = time.time() - retention_days * 86400
    purged = 0
    with get_conn(DB_FEED) as conn:
        try:
            rows = conn.execute("SELECT snapshot_id FROM feed_snapshots WHERE fetched_at < ?",
                                (cutoff,)).fetchall()
            ids = [r["snapshot_id"] for r in rows]
            if ids and dry_run:
                purged = len(ids)
            elif ids:
                ph = ",".join(["?"] * len(ids))
                conn.execute(f"DELETE FROM feed_songs WHERE snapshot_id IN ({ph})", ids)
                conn.execute(f"DELETE FROM feed_snapshots WHERE snapshot_id IN ({ph})", ids)
                purged = len(ids)
        except Exception as e:
            logger.warning("prune feed snapshots failed: %s", e)
    logger.info("  Feed retention: %s %d snapshots older than %dd.",
                "would purge" if dry_run else "purged", purged, retention_days)
    return purged

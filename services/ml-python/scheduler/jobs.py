"""
scheduler/jobs.py — APScheduler async job definitions (MAX).

Staggered VPS schedule (never scrape + train at once):
  :00  scrape (hourly fast top-100)
  :10  push   (hourly Top-10 per user → bot)
  :30  light-train (ALS + retrievers + two-tower + sequence)
  02:00 listen (nightly audio: machine hears ~150 tracks)
  03:00 deep-train (all + FeatureMF + SVD + weekly NCF + blender)
  03:30 feed_deep (nightly 2–5k) — runs AFTER deep-train to avoid overlap
  04:00 clean (purge + VACUUM)

OOM guard: each training job logs peak RSS; scheduler refuses overlap
via lock file (config.TRAIN_LOCK_FILE).
"""

import asyncio
import functools
import logging
import time

logger = logging.getLogger("parlay.scheduler")

# These are populated by main.py after init
_pipeline = None
_trainer = None
_bot_push_callback = None   # async fn(user_id, recs) — RecReady emitter
_service = None             # MLService: opt-in users + events out


def _logged(name: str):
    """Every job leaves a trace in ops.joblog (no more blind grepping)."""
    def deco(fn):
        @functools.wraps(fn)
        async def inner(*a, **k):
            from ops.joblog import log_job
            t0 = time.time()
            try:
                out = await fn(*a, **k)
                log_job(name, time.time() - t0, True,
                        str(out)[:200] if isinstance(out, (int, str)) else "")
                return out
            except Exception as e:
                log_job(name, time.time() - t0, False, str(e)[:200])
                raise
        return inner
    return deco


def register(pipeline, trainer, bot_push_callback=None, service=None):
    global _pipeline, _trainer, _bot_push_callback, _service
    _pipeline = pipeline
    _trainer = trainer
    _bot_push_callback = bot_push_callback
    _service = service


def _rss_mb() -> float:
    try:
        import resource
        return float(resource.getrusage(resource.RUSAGE_SELF).ru_maxrss) / 1024.0
    except Exception:
        return 0.0


def _train_locked() -> bool:
    try:
        from config import TRAIN_LOCK_FILE
        if TRAIN_LOCK_FILE.exists():
            age = time.time() - TRAIN_LOCK_FILE.stat().st_mtime
            if age < 4 * 3600:
                return True
    except Exception:
        pass
    return False


@_logged("feed_refresh")
async def feed_refresh_job():
    """Hourly :00 — scrape YouTube top-100."""
    from config import DISCOVERY_ENABLED
    if not DISCOVERY_ENABLED:
        logger.info("  feed_refresh skipped: discovery disabled (catalog truth = backend upserts).")
        return
    if _train_locked():
        logger.warning("  feed_refresh skipped: training lock held (stagger).")
        return
    logger.info("⏰  [JOB] feed_refresh_job starting... RSS=%.0f MB", _rss_mb())
    try:
        from core.scraper import scrape_yt_feed
        songs = await scrape_yt_feed()
        if _pipeline:
            _pipeline.fit_tfidf()
        logger.info("  Feed refreshed: %d songs", len(songs))
    except Exception as e:
        logger.error("  feed_refresh_job FAILED: %s", e, exc_info=True)


@_logged("feed_deep")
async def feed_deep_job():
    """Nightly 03:30 — deep scrape 2–5k (discographies/moods/charts/related)."""
    from config import DISCOVERY_ENABLED
    if not DISCOVERY_ENABLED:
        logger.info("  feed_deep skipped: discovery disabled.")
        return
    if _train_locked():
        logger.warning("  feed_deep skipped: training lock held.")
        return
    logger.info("⏰  [JOB] feed_deep_job starting... RSS=%.0f MB", _rss_mb())
    try:
        from core.scraper import scrape_deep_feed
        from core.database import get_conn
        from config import DB_CATALOG
        seeds: list[str] = []
        try:
            with get_conn(DB_CATALOG) as conn:
                rows = conn.execute("SELECT title FROM songs ORDER BY view_count DESC LIMIT 10").fetchall()
                seeds = [r["title"] for r in rows]
        except Exception:
            pass
        songs = await scrape_deep_feed(seeds)
        if _pipeline:
            _pipeline.fit_tfidf()
        logger.info("  Deep feed: %d songs", len(songs))
    except Exception as e:
        logger.error("  feed_deep_job FAILED: %s", e, exc_info=True)


@_logged("rec_push")
async def rec_push_job(user_ids: list | None = None):
    """Hourly :10 — Top-10 RecReady per OPTED-IN user.

    Recipients are dynamic (companion_prefs.push_opt_in, set via
    ml.prefs) — no boot-fixed list, no Telegram send from ML.
    Explicit user_ids (operator --once) bypass opt-in. On the digest
    weekday the same job also emits CompanionMessage digests to
    digest-opted-in users (keeps the 7-job stagger).
    """
    if not _pipeline:
        logger.warning("  Pipeline not initialised.")
        return
    if user_ids:
        targets = [{"user_id": int(u), "chat_id": 0} for u in user_ids]
    elif _service is not None:
        targets = _service.opted_in_users("push")
    else:
        targets = []
    logger.info("⏰  [JOB] rec_push_job for %d users... RSS=%.0f MB",
                len(targets), _rss_mb())
    for t in targets:
        uid = t["user_id"]
        try:
            if _service is not None and not user_ids:
                _service.push_recommendations(uid, t.get("chat_id", 0))
            else:
                recs = _pipeline.recommend(uid)
                if recs and _bot_push_callback:
                    await _bot_push_callback(uid, recs)
            logger.info("  User %s: RecReady emitted", uid)
        except Exception as e:
            logger.error("  rec_push_job FAILED for user %s: %s", uid, e, exc_info=True)
    # Weekly digest (CompanionMessage), same staggered job.
    try:
        import datetime as _dt
        from config import DIGEST_HOUR, DIGEST_WEEKDAY
        _now = _dt.datetime.now()
        if (_service is not None and _now.weekday() == DIGEST_WEEKDAY
                and _now.hour == DIGEST_HOUR):
            for t in _service.opted_in_users("digest"):
                _service.push_digest(t["user_id"], t.get("chat_id", 0))
    except Exception as e:
        logger.warning("digest emit skipped: %s", e)


@_logged("retrain")
async def retrain_job(light: bool = True):
    """:30 light-train or 03:00 deep-train. Never overlaps scrape (lock)."""
    kind = "light-train" if light else "deep-train"
    logger.info("⏰  [JOB] %s starting... RSS=%.0f MB", kind, _rss_mb())
    if not _trainer:
        logger.warning("  Trainer not initialised.")
        return
    if _train_locked():
        logger.warning("  %s skipped: lock held.", kind)
        return
    try:
        loop = asyncio.get_event_loop()
        svd, ncf, metrics = await loop.run_in_executor(
            None, lambda: _trainer.run(use_synthetic=False, light=light)
        )
        if _pipeline and metrics.get("version"):
            # Hot-swap ONLY the registry-promoted bundle: a staging
            # run that failed promotion must not change serving.
            try:
                svd, ncf = _trainer.load_promoted()
                bundle = {"als": _trainer.als, "feature_mf": _trainer.feature_mf,
                          "retrievers": _trainer.retrievers,
                          "sequence": _trainer.sequence,
                          "two_tower": _trainer.two_tower,
                          "blender": _trainer.blender}
                from trainer.engine import get_registry
                prod = get_registry("prod") or {}
                _pipeline.set_models(svd, ncf, version=prod.get("model_version", "v0"),
                                     max_bundle=bundle)
            except Exception as e:
                logger.warning("promoted hot-swap skipped: %s", e)
            _pipeline.fit_tfidf()
        logger.info("  %s complete. Metrics: %s RSS=%.0f MB", kind, metrics, _rss_mb())
    except Exception as e:
        logger.error("  %s FAILED: %s", kind, e, exc_info=True)


@_logged("audio_listen")
async def audio_listen_job():
    """Nightly 02:00 — the machine listens: ~150 priority tracks → audio_features."""
    logger.info("⏰  [JOB] audio_listen_job starting... RSS=%.0f MB", _rss_mb())
    if _train_locked():
        logger.warning("  listen skipped: training lock held.")
        return
    try:
        from audio.listener import listen_night
        loop = asyncio.get_event_loop()
        stats = await loop.run_in_executor(None, listen_night)
        logger.info("  Listening night complete: %s RSS=%.0f MB", stats, _rss_mb())
    except Exception as e:
        logger.error("  audio_listen_job FAILED: %s", e, exc_info=True)


@_logged("catalog_clean")
async def catalog_clean_job(dry_run: bool = False):
    """Daily 04:00 — purge stale + VACUUM (weekly vacuum).

    dry_run=True: report would-delete counts, change nothing.
    """
    logger.info("⏰  [JOB] catalog_clean_job%s... RSS=%.0f MB",
                " (DRY RUN)" if dry_run else "", _rss_mb())
    try:
        from core.database import get_conn, DB_CATALOG
        from core.scraper import prune_old_feed_snapshots
        cutoff = time.time() - 7 * 86400
        with get_conn(DB_CATALOG) as conn:
            if dry_run:
                row = conn.execute(
                    "SELECT COUNT(*) c FROM songs WHERE last_seen < ? AND times_fetched < 3",
                    (cutoff,)).fetchone()
                purged = int(row["c"]) if row else 0
                logger.info("  DRY RUN: would purge %d stale songs (no VACUUM).", purged)
                pruned = prune_old_feed_snapshots(dry_run=True)
                logger.info("  DRY RUN: would prune %d old snapshots.", pruned)
                return purged + pruned
            cur = conn.execute(
                "DELETE FROM songs WHERE last_seen < ? AND times_fetched < 3",
                (cutoff,)
            )
            purged = cur.rowcount
            # Weekly VACUUM (cheap guard: only on Mondays ~04:00).
            try:
                import datetime
                if datetime.datetime.now().weekday() == 0:
                    conn.execute("VACUUM")
            except Exception as e:
                logger.warning("  VACUUM skipped: %s", e)
            logger.info("  Catalog: purged %d stale songs.", purged)
        pruned = prune_old_feed_snapshots()
        return purged + pruned
    except Exception as e:
        logger.error("  catalog_clean_job FAILED: %s", e, exc_info=True)
        return 0


def build_scheduler(user_ids: list | None = None):
    """Staggered cron schedule. Call .start() after loop is running."""
    try:
        from apscheduler.schedulers.asyncio import AsyncIOScheduler
        from apscheduler.triggers.cron import CronTrigger
    except ImportError:
        logger.error("APScheduler not installed. `pip install apscheduler`")
        return None

    scheduler = AsyncIOScheduler()
    scheduler.add_job(feed_refresh_job, CronTrigger(minute=0), id="feed_refresh",
                      name="YT Feed Refresh (:00)", replace_existing=True)
    from config import PUSH_MINUTE
    scheduler.add_job(rec_push_job, CronTrigger(minute=PUSH_MINUTE), args=[user_ids or None], id="rec_push",
                      name="Rec Push (:10)", replace_existing=True)
    scheduler.add_job(retrain_job, CronTrigger(minute=30), kwargs={"light": True}, id="light_train",
                      name="Light Train (:30)", replace_existing=True)
    scheduler.add_job(audio_listen_job, CronTrigger(hour=2, minute=0), id="audio_listen",
                      name="Audio Listen (02:00)", replace_existing=True)
    scheduler.add_job(retrain_job, CronTrigger(hour=3, minute=0), kwargs={"light": False}, id="deep_train",
                      name="Deep Train (03:00)", replace_existing=True)
    scheduler.add_job(feed_deep_job, CronTrigger(hour=3, minute=30), id="feed_deep",
                      name="Deep Feed (03:30)", replace_existing=True)
    scheduler.add_job(catalog_clean_job, CronTrigger(hour=4, minute=0), id="catalog_clean",
                      name="Catalog Clean (04:00)", replace_existing=True)
    logger.info("Scheduler built with 7 staggered jobs (:00/:10/:30/02:00/03:00/03:30/04:00).")
    return scheduler

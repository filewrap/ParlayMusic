#!/usr/bin/env python3
"""main.py — ml-python daemon (NeuroSync + Gate + Compass), step 6.

Compass (step 5) runs IN-PROCESS here: CompassWorker is constructed
from env, started with the daemon, routed every compass.* action by
server.MlServer, and its CompassDelivery events forward to the
backend broker over the same socket (compass/INTEGRATION.md). One
ml-python process, one socket, one backend client.

Third process of the unified stack: own UDS socket
(<data>/parlay-ml.sock, same length-prefixed JSON envelope as
core<->backend), backend-go sole client/broker, NO Telegram token.
Pushes leave as RecReady/CompanionMessage events; core renders rich
cards. Scheduler keeps its 7 staggered jobs; scrape is discovery
only (catalog truth = backend catalog.upsert).

Usage:
  python main.py                 # daemon: UDS server + scheduler
  python main.py --once --user-ids 1,2   # one rec cycle (events/log)
  python main.py --bootstrap     # synthetic seed (seed_only) + train
  python main.py --train|--light-train|--deep-train|--weekly-ncf
  python main.py --status|--rollback|--clean-dry-run|--smoke
"""

import argparse
import asyncio
import json
import logging
import signal
import sys
from logging.handlers import RotatingFileHandler
from typing import Optional

from config import LOGS_DIR, MODELS_DIR, SOCKET_PATH, STACK_DATA_DIR
from core.database import bootstrap_all
from pipeline.recommender import NeuroSyncPipeline
from scheduler import jobs
from service import MLService
from trainer.engine import TrainingEngine

FEATURE_NAME = "NeuroSync"
FEATURE_TAG = "Beta"
logger = logging.getLogger("parlay.main")


def setup_logging(level: str = "INFO") -> None:
    root = logging.getLogger("parlay")
    root.setLevel(getattr(logging, level.upper(), logging.INFO))
    root.propagate = False
    fmt = logging.Formatter("%(asctime)s | %(levelname)-7s | %(name)-18s | %(message)s",
                            datefmt="%Y-%m-%d %H:%M:%S")
    console = logging.StreamHandler(sys.stdout)
    console.setFormatter(fmt)
    root.addHandler(console)
    try:
        fh = RotatingFileHandler(LOGS_DIR / "neurosync.log",
                                 maxBytes=5 * 1024 * 1024, backupCount=3,
                                 encoding="utf-8")
        fh.setFormatter(fmt)
        root.addHandler(fh)
    except OSError as e:
        root.warning("Could not open log file (%s). Console only.", e)


def _bundle(trainer: TrainingEngine) -> dict:
    return {"als": trainer.als, "feature_mf": trainer.feature_mf,
            "retrievers": trainer.retrievers, "sequence": trainer.sequence,
            "two_tower": trainer.two_tower, "blender": trainer.blender}


async def _async_main(args: argparse.Namespace) -> int:
    loop = asyncio.get_running_loop()
    bootstrap_all()
    try:
        from core.scraper import rebuild_bloom_from_catalog
        rebuild_bloom_from_catalog()
    except Exception as e:
        logger.warning("bloom rebuild skipped: %s", e)

    if args.status:
        from ops.status import status as _s
        print(json.dumps(_s(), indent=2, default=str))
        return 0
    if args.rollback:
        from trainer.engine import rollback_prod
        result = rollback_prod()
        print(json.dumps(result, indent=2, default=str))
        return 1 if result["status"] == "blocked" else 0
    if args.clean_dry_run:
        n = await jobs.catalog_clean_job(dry_run=True)
        print(f"DRY RUN: would remove ~{n} catalog rows + old snapshots.")
        return 0

    trainer = TrainingEngine()
    if args.bootstrap or args.train or args.light_train or args.deep_train or args.weekly_ncf or args.smoke:
        light = bool(args.light_train) and not bool(args.deep_train)
        svd, ncf, metrics = await loop.run_in_executor(None, lambda: trainer.run(
            use_synthetic=args.bootstrap,
            n_synthetic_songs=args.synthetic_songs,
            n_synthetic_users=args.synthetic_users,
            synthetic_interactions_per_user=args.synthetic_interactions,
            light=light, force_ncf=bool(args.weekly_ncf), smoke=bool(args.smoke)))
        logger.info("Training complete -> %s", metrics)
        if args.smoke:
            print("SMOKE:", json.dumps(metrics, indent=2, default=str))
            return 1 if metrics.get("error") else 0
        # Explicit CLI jobs terminate; they must not replace the running daemon socket.
        print(json.dumps(metrics, default=str))
        return 1 if metrics.get("error") else 0
    else:
        svd, ncf = trainer.load_promoted()
        if svd is None and ncf is None and not any(_bundle(trainer).values()):
            logger.warning("No promoted checkpoints in %s — degraded "
                           "(content+bandit+recency). --bootstrap/--train first.",
                           MODELS_DIR)
    from trainer.engine import get_registry
    version = (get_registry("prod") or {}).get("model_version") or "v0"
    pipeline = NeuroSyncPipeline(svd_model=svd, ncf_model=ncf, max_bundle=_bundle(trainer))
    pipeline.set_models(svd, ncf, version=version, max_bundle=_bundle(trainer))
    pipeline.fit_tfidf()
    service = MLService(pipeline=pipeline, trainer=trainer)

    async def _push(user_id: int, recs: list) -> None:
        from notifier.telegram import push_recommendations
        await push_recommendations(user_id, recs)

    jobs.register(pipeline=pipeline, trainer=trainer,
                  bot_push_callback=_push, service=service)

    if args.once or args.refresh_feed:
        await jobs.feed_refresh_job()
    if args.once:
        user_ids = args.user_ids or [t["user_id"] for t in service.opted_in_users("push")]
        for uid in user_ids:
            out = service.recommend({"user_id": uid, "mood": args.mood or ""})
            print(json.dumps({"user_id": uid, **out}, indent=2, default=str))
        return 0

    # Compass in-process (step 5 worker, step 6 host). State lives
    # in the shared data dir unless COMPASS_* env overrides; a
    # Compass start failure degrades compass.* to not_found and is
    # logged loudly — it must not take NeuroSync down with it.
    compass_worker = None
    try:
        import os as _os
        _os.environ.setdefault("COMPASS_DB_PATH",
                               str(STACK_DATA_DIR / "compass.sqlite3"))
        _os.environ.setdefault("COMPASS_MODEL_DIR",
                               str(STACK_DATA_DIR / "compass-models"))
        from compass import CompassWorker
        compass_worker = CompassWorker.from_env()
        await compass_worker.start()
        logger.info("compass worker in-process (hourly scheduler on)")
    except Exception:
        logger.exception("compass worker failed to start; "
                         "compass.* will answer not_found")
        compass_worker = None
    from server import MlServer
    server = MlServer(service, SOCKET_PATH, compass=compass_worker)
    # Event sinks for gate announce / notifier (CompanionMessage/RecReady).
    from gate.announce import register_sink as _gate_sink
    from notifier.telegram import register_sink as _notif_sink
    _gate_sink(service.emit)
    _notif_sink(service.emit)
    await server.start()

    scheduler = jobs.build_scheduler(args.user_ids)
    if scheduler is None:
        # Degraded, not dead: serving/recommend/feedback still work;
        # only the 7 staggered jobs are off. Docker image pins
        # APScheduler, so this is a bare-metal misinstall signal.
        logger.error("APScheduler unavailable — serving without "
                     "scheduler. pip install -r requirements.txt")
    else:
        scheduler.start()
    from ops.status import clear_pidfile, write_pidfile
    write_pidfile()
    logger.info("%s (%s) running; socket %s", FEATURE_NAME, FEATURE_TAG, SOCKET_PATH)
    stop = asyncio.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        try:
            loop.add_signal_handler(sig, stop.set)
        except (NotImplementedError, ValueError):
            pass
    try:
        await stop.wait()
    finally:
        if scheduler is not None:
            scheduler.shutdown(wait=False)
        if compass_worker is not None:
            await compass_worker.stop()
        await server.stop()
        clear_pidfile()
    return 0


def _csv_ints(raw: str) -> list[int]:
    try:
        return [int(x) for x in raw.replace(" ", "").split(",") if x]
    except ValueError as e:
        raise argparse.ArgumentTypeError(f"expected comma-separated integers, got {raw!r}") from e


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="ml-python",
                                description="Parlay-ML NeuroSync + Gate service")
    p.add_argument("--once", action="store_true", help="one feed + rec cycle, then exit")
    p.add_argument("--bootstrap", action="store_true", help="seed synthetic (seed_only) + train")
    p.add_argument("--train", action="store_true", help="deep train")
    p.add_argument("--light-train", action="store_true")
    p.add_argument("--deep-train", action="store_true")
    p.add_argument("--weekly-ncf", action="store_true")
    p.add_argument("--mood", default="")
    p.add_argument("--status", action="store_true")
    p.add_argument("--smoke", action="store_true")
    p.add_argument("--clean-dry-run", action="store_true")
    p.add_argument("--rollback", action="store_true")
    p.add_argument("--refresh-feed", action="store_true")
    p.add_argument("--user-ids", type=_csv_ints, default=None)
    p.add_argument("--synthetic-songs", type=int, default=10000)
    p.add_argument("--synthetic-users", type=int, default=100)
    p.add_argument("--synthetic-interactions", type=int, default=200)
    p.add_argument("--log-level", default="INFO",
                   choices=["DEBUG", "INFO", "WARNING", "ERROR"])
    return p


def main() -> int:
    args = build_parser().parse_args()
    setup_logging(args.log_level)
    try:
        return asyncio.run(_async_main(args))
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    sys.exit(main())

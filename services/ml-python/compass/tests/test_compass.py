"""Compass tests, adapted from Parlay tests/test_ml.py (step 5).

Same behaviours pinned as the source suite (opt-in, exposure-bound
idempotent feedback, five-dislike pause, BPR pairwise learning,
temporal metrics, private reloadable artifact, delete retrain,
serialized model ops, failed publish keeps previous model, 10k
catalog mechanics) plus the worker action/delivery contract.
unittest only — no pytest in the sandbox. Run from
services/ml-python/:  python3 -m unittest discover -s compass/tests
"""

from __future__ import annotations

import asyncio
import json
import os
import stat
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from unittest import mock

import numpy as np

from compass import CompassActionError, CompassService, CompassWorker
from compass.service import CompassService as Service


class CompassTestCase(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def service(self) -> CompassService:
        return CompassService(self.tmp / "compass.db", self.tmp / "models")


class TestContract(CompassTestCase):
    def test_contract_validation_and_opt_in(self) -> None:
        compass = self.service()
        compass.ingest_track("a", "Alpha", tags=["rock"])
        self.assertEqual(compass.recommend("u"), [])
        with self.assertRaises(ValueError):
            compass.set_preferences("u", True, count=11)
        with self.assertRaises(ValueError):
            compass.set_preferences("u", True, quiet_start=22)
        compass.set_preferences("u", True, count=1)
        result = compass.recommend("u", 1)
        self.assertEqual(
            set(result[0]),
            {"id", "title", "source_url", "score", "reason", "model_version"},
        )
        self.assertEqual(result[0]["reason"], "cold-start chart fallback")
        pref = compass.preference("u")
        self.assertIsNotNone(pref)
        assert pref is not None
        self.assertTrue(pref["enabled"])
        self.assertEqual(pref["recommendation_count"], 1)

    def test_feedback_requires_exposure_and_is_idempotent(self) -> None:
        compass = self.service()
        compass.ingest_track("a", "Alpha")
        compass.set_preferences("u", True)
        with self.assertRaisesRegex(ValueError, "exposure"):
            compass.feedback("u", "a", True, "feedback-0")
        compass.recommend("u")
        self.assertTrue(compass.feedback("u", "a", True, "feedback-1"))
        self.assertFalse(compass.feedback("u", "a", True, "feedback-2"))
        self.assertTrue(compass.record_event("u", "a", "play", "play-1"))
        self.assertFalse(compass.record_event("u", "a", "play", "play-1"))

    def test_click_does_not_burn_feedback_exposure(self) -> None:
        # Step 9 E2E: room queue_add records a click bound to the
        # exposure; the later +/- verdict must still be accepted.
        compass = self.service()
        compass.ingest_track("a", "Alpha")
        compass.set_preferences("u", True)
        compass.recommend("u")
        self.assertTrue(compass.record_event("u", "a", "click", "click-1"))
        self.assertTrue(compass.feedback("u", "a", True, "feedback-1"))
        self.assertFalse(compass.feedback("u", "a", False, "feedback-2"))

    def test_five_dislikes_pause_until_enable_or_reset(self) -> None:
        compass = self.service()
        compass.set_preferences("u", True)
        for number in range(5):
            track = f"t{number}"
            compass.ingest_track(track, track)
            self.assertEqual(compass.recommend("u", 1)[0]["id"], track)
            self.assertTrue(compass.feedback("u", track, False, f"negative-{number}"))
        self.assertEqual(compass.recommend("u"), [])
        compass.set_preferences("u", True)
        compass.ingest_track("new", "New")
        self.assertTrue(compass.recommend("u", 1))

    def test_quiet_hours_wrap_and_timezone(self) -> None:
        from datetime import UTC, datetime

        pref = {"quiet_start": 22, "quiet_end": 7, "timezone": "UTC"}
        self.assertTrue(Service._quiet(pref, datetime(2026, 1, 1, 23, tzinfo=UTC)))
        self.assertTrue(Service._quiet(pref, datetime(2026, 1, 1, 6, tzinfo=UTC)))
        self.assertFalse(Service._quiet(pref, datetime(2026, 1, 1, 12, tzinfo=UTC)))
        day = {"quiet_start": 9, "quiet_end": 17, "timezone": "Asia/Kolkata"}
        # 04:00 UTC = 09:30 IST, inside quiet hours.
        self.assertTrue(Service._quiet(day, datetime(2026, 1, 1, 4, tzinfo=UTC)))
        self.assertFalse(Service._quiet(day, datetime(2026, 1, 1, 0, tzinfo=UTC)))
        self.assertFalse(
            Service._quiet(
                {"quiet_start": None, "quiet_end": None, "timezone": "UTC"},
                datetime(2026, 1, 1, 3, tzinfo=UTC),
            )
        )


class TestModel(CompassTestCase):
    def test_bpr_learns_explicit_pairwise_preference(self) -> None:
        compass = self.service()
        for track in ("liked", "disliked", "other"):
            compass.ingest_track(track, track)
        compass.set_preferences("learner", True)
        compass.record_event("learner", "liked", "play", "positive-1")
        compass.store.add_exposures("learner", ["disliked"], "seed")
        compass.feedback("learner", "disliked", False, "negative-1")
        metrics = compass.train()
        scores = compass.ranker.collaborative_scores("learner", ["liked", "disliked"])
        self.assertEqual(metrics["training_pairs"], 40)
        self.assertGreater(scores["liked"], scores["disliked"])

    def test_temporal_metrics_and_private_reloadable_artifact(self) -> None:
        compass = self.service()
        for number, tag in enumerate(("rock", "rock", "jazz", "jazz")):
            compass.ingest_track(f"t{number}", f"Track {number}", tags=[tag])
        for user, liked in (("u1", ("t0", "t1")), ("u2", ("t2", "t3"))):
            compass.set_preferences(user, True)
            for number, track in enumerate(liked):
                compass.record_event(user, track, "play", f"{user}-{number}")
        metrics = compass.train()
        self.assertGreater(metrics["training_pairs"], 0)
        self.assertEqual(metrics["evaluated_users"], 2)
        self.assertTrue(0 <= metrics["recall_at_10"] <= 1)
        self.assertTrue(0 <= metrics["ndcg_at_10"] <= 1)
        pointer_path = self.tmp / "models" / "current.json"
        pointer = json.loads(pointer_path.read_text())
        artifact = self.tmp / "models" / pointer["artifact"]
        self.assertTrue(artifact.exists())
        self.assertEqual(stat.S_IMODE(artifact.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(pointer_path.stat().st_mode), 0o600)
        reloaded = CompassService(self.tmp / "compass.db", self.tmp / "models")
        self.assertEqual(reloaded.ranker.version, metrics["model_version"])

    def test_delete_retrains_empty_model_and_purges_user(self) -> None:
        compass = self.service()
        compass.ingest_track("a", "Alpha")
        compass.set_preferences("private-user", True)
        compass.record_event("private-user", "a", "play", "private-play")
        compass.train()
        self.assertIn("private-user", compass.ranker.users)
        old_artifact = next((self.tmp / "models").glob("*.npz"))

        compass.delete_user("private-user")

        self.assertEqual(compass.recommend("private-user"), [])
        self.assertNotIn("private-user", compass.ranker.users)
        artifacts = list((self.tmp / "models").glob("*.npz"))
        self.assertEqual(len(artifacts), 1)
        self.assertNotIn(old_artifact, artifacts)
        with np.load(artifacts[0], allow_pickle=False) as model:
            self.assertNotIn("private-user", model["users"].tolist())

    def test_model_operations_are_serialized_across_threads(self) -> None:
        compass = self.service()
        for number in range(20):
            compass.ingest_track(f"t{number}", f"Track {number}")
        compass.set_preferences("u", True)
        compass.record_event("u", "t0", "play", "play")
        compass.train()
        active = 0
        maximum = 0
        original = compass.ranker.collaborative_scores

        def guarded_scores(user_id: str, item_ids: list[str]) -> dict[str, float]:
            nonlocal active, maximum
            active += 1
            maximum = max(maximum, active)
            try:
                return original(user_id, item_ids)
            finally:
                active -= 1

        compass.ranker.collaborative_scores = guarded_scores  # type: ignore[method-assign]
        with ThreadPoolExecutor(max_workers=4) as workers:
            futures = [workers.submit(compass.recommend, "u", 1) for _ in range(3)]
            futures.append(workers.submit(compass.reset_user, "u"))
            for future in futures:
                future.result()
        self.assertEqual(maximum, 1)

    def test_failed_publish_keeps_previous_model(self) -> None:
        compass = self.service()
        compass.ingest_track("a", "Alpha")
        compass.set_preferences("u", True)
        compass.record_event("u", "a", "play", "play")
        first = compass.train()
        pointer_path = self.tmp / "models" / "current.json"
        previous_pointer = pointer_path.read_text()
        previous_version = compass.ranker.version
        original_replace = os.replace

        def fail_replace(source: object, destination: object) -> None:
            if str(destination).endswith("current.json"):
                raise OSError("simulated pointer failure")
            original_replace(source, destination)  # type: ignore[arg-type]

        with mock.patch("compass.model.os.replace", fail_replace):
            with self.assertRaisesRegex(OSError, "pointer failure"):
                compass.train()
        self.assertEqual(pointer_path.read_text(), previous_pointer)
        self.assertEqual(compass.ranker.version, previous_version)
        self.assertEqual(previous_version, first["model_version"])

    def test_ten_thousand_catalog_mechanics(self) -> None:
        compass = self.service()
        compass.set_preferences("synthetic", True)
        for number in range(10_000):
            compass.ingest_track(
                f"item-{number}", f"Synthetic {number}", tags=[f"bucket-{number % 20}"]
            )
        result = compass.recommend("synthetic", 10)
        self.assertEqual(len(result), 10)
        self.assertEqual(len({item["id"] for item in result}), 10)
        second = compass.recommend("synthetic", 10)
        self.assertFalse({i["id"] for i in result} & {i["id"] for i in second})


class TestWorker(CompassTestCase):
    def run_async(self, coro):  # type: ignore[no-untyped-def]
        return asyncio.run(coro)

    def test_actions_round_trip(self) -> None:
        async def scenario() -> None:
            worker = CompassWorker(self.service())
            ping = await worker.handle_action("compass.ping", {})
            self.assertEqual(ping["service"], "compass")
            await worker.handle_action(
                "compass.track.ingest", {"track_id": "a", "title": "Alpha"}
            )
            prefs = await worker.handle_action(
                "compass.prefs.set", {"user_id": "7", "enabled": True, "count": 3}
            )
            self.assertTrue(prefs["preference"]["enabled"])
            rec = await worker.handle_action(
                "compass.recommend", {"user_id": "7", "limit": 1}
            )
            self.assertEqual(rec["items"][0]["id"], "a")
            fb = await worker.handle_action(
                "compass.feedback",
                {"user_id": "7", "track_id": "a", "positive": True, "event_id": "e1"},
            )
            self.assertTrue(fb["accepted"])
            ev = await worker.handle_action(
                "compass.event",
                {
                    "user_id": "7",
                    "track_id": "b",
                    "event_type": "play",
                    "event_id": "e2",
                    "track": {"title": "Beta", "artist": "B"},
                    "context": {"chat_id": -1001},
                },
            )
            self.assertTrue(ev["accepted"])
            status = await worker.handle_action("compass.status", {"user_id": "7"})
            self.assertIn("model_version", status)
            with self.assertRaises(CompassActionError) as ctx:
                await worker.handle_action("compass.nope", {})
            self.assertEqual(ctx.exception.code, "not_found")
            with self.assertRaises(CompassActionError) as ctx:
                await worker.handle_action(
                    "compass.feedback",
                    {
                        "user_id": "7",
                        "track_id": "b",
                        "positive": True,
                        "event_id": "e3",
                    },
                )
            self.assertEqual(ctx.exception.code, "bad_request")

        self.run_async(scenario())

    def test_delivery_ack_blocked_and_timeout(self) -> None:
        async def scenario() -> None:
            worker = CompassWorker(self.service(), delivery_ack_timeout=0.2)
            seen: list[dict] = []

            async def sink(event: str, data: dict) -> None:
                seen.append({"event": event, **data})
                await worker.handle_action(
                    "compass.delivery_result",
                    {"delivery_id": data["delivery_id"], "ok": False, "blocked": True},
                )

            worker.set_event_sink(sink)
            result = await worker._deliver("7", "picks", [{"id": "a"}])
            self.assertEqual(result, "blocked")
            self.assertEqual(seen[0]["event"], "CompassDelivery")
            self.assertEqual(seen[0]["user_id"], "7")

            async def silent_sink(event: str, data: dict) -> None:
                return None

            worker.set_event_sink(silent_sink)
            # Unknown outcome keeps the user enabled (True), never blocks.
            self.assertTrue(await worker._deliver("7", "picks", [{"id": "a"}]))

            worker.set_event_sink(None)
            self.assertFalse(worker.delivery_available)
            self.assertTrue(await worker._deliver("7", "picks", [{"id": "a"}]))

        self.run_async(scenario())

    def test_socket_server_envelope_and_delivery(self) -> None:
        async def scenario() -> None:
            from compass.worker import CompassSocketServer, encode_frame

            worker = CompassWorker(self.service(), delivery_ack_timeout=5)
            sock = self.tmp / "ml.sock"
            server = CompassSocketServer(worker, sock)
            await server.start()
            try:
                reader, writer = await asyncio.open_unix_connection(str(sock))

                async def call(request_id: int, action: str, payload: dict) -> dict:
                    writer.write(
                        encode_frame(
                            json.dumps(
                                {
                                    "type": "request",
                                    "request_id": request_id,
                                    "action": action,
                                    "payload": payload,
                                }
                            ).encode()
                        )
                    )
                    await writer.drain()
                    while True:
                        header = await asyncio.wait_for(reader.readexactly(4), 5)
                        length = int.from_bytes(header, "little")
                        frame = json.loads(
                            await asyncio.wait_for(reader.readexactly(length), 5)
                        )
                        if frame.get("type") == "event":
                            # Answer the delivery like the broker would.
                            await call(
                                99,
                                "compass.delivery_result",
                                {
                                    "delivery_id": frame["data"]["delivery_id"],
                                    "ok": True,
                                },
                            )
                            continue
                        return frame

                resp = await call(1, "compass.ping", {})
                self.assertTrue(resp["ok"])
                self.assertEqual(resp["request_id"], 1)
                resp = await call(
                    2, "compass.track.ingest", {"track_id": "a", "title": "Alpha"}
                )
                self.assertTrue(resp["ok"])
                await call(
                    3, "compass.prefs.set", {"user_id": "7", "enabled": True}
                )
                # Drive one delivery through the socket event + ack.
                deliver_task = asyncio.create_task(
                    worker._deliver("7", "picks", [{"id": "a", "title": "Alpha"}])
                )
                # The ack is sent by call()'s event branch; trigger a
                # read by issuing another request.
                resp = await call(4, "compass.status", {"user_id": "7"})
                self.assertTrue(resp["ok"])
                self.assertTrue(await asyncio.wait_for(deliver_task, 5))
                writer.close()
            finally:
                await server.stop()

        self.run_async(scenario())


if __name__ == "__main__":
    unittest.main()

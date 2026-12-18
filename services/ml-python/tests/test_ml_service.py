"""Unit tests on temp DBs (env set before any ml import)."""
import os
import sys
import tempfile

os.environ["PARLAY_DATA_DIR"] = tempfile.mkdtemp(prefix="parlay-ml-test-")
sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))



def _bootstrap():
    from core.database import bootstrap_all
    bootstrap_all()


_bootstrap()


def test_identity_canonical_and_seed():
    from identity import canonical_id, canonical_track_id, is_playable_id, is_seed_id
    assert canonical_id("dQw4w9WgXcQ") == "youtube:dQw4w9WgXcQ"
    assert canonical_id("spotify:abc") == "spotify:abc"
    assert canonical_track_id({"id": "yt:xyz123", "source": "youtube"}) == "youtube:xyz123"
    assert canonical_track_id({"id": "abc", "source": "spotify"}) == "spotify:abc"
    assert is_seed_id("owner_mehrama") and not is_playable_id("owner_mehrama")
    assert is_playable_id("youtube:dQw4w9WgXcQ")


def test_ndcg_ideal_from_full_relevance():
    from eval.metrics import ndcg_at_k
    # One hit at rank 1 out of 10 relevant must NOT score 1.0.
    v = ndcg_at_k(["a"], {chr(97 + i) for i in range(10)}, k=10)
    assert 0.2 < v < 0.4, v
    assert ndcg_at_k(["a", "b"], {"a", "b"}, k=10) == 1.0


def test_blender_feature_parity_shape():
    from ranker.blender import FEATURES, build_features, feature_vector
    meta = {"last_seen": 0, "first_seen": 0}
    feats = build_features(meta, {"als": 0.5}, bandit_expected=0.75,
                           repeat_count=3)
    assert set(feats) == set(FEATURES)
    assert feats["bandit"] == 0.5
    assert feats["repeat_pen"] == 1.0
    assert len(feature_vector(feats)) == 12
    # freshness (first_seen) and recency (last_seen) are distinct
    import time
    now = time.time()
    f2 = build_features({"last_seen": now, "first_seen": now - 30 * 86400},
                        {}, 0.5)
    assert f2["recency"] > f2["freshness"]


def test_feature_mf_cold_song_uses_features_not_hash():
    import numpy as np
    from models.feature_mf import FeatureMF
    m = FeatureMF(n_factors=8, epochs=1)
    frame = [{"user_id": 1 + i % 2, "song_id": f"youtube:s{i}", "plan_reward": 3.0}
             for i in range(20)]
    # Catalog rows so _prepare finds genre features.
    from service import MLService
    svc = MLService()
    svc.catalog_upsert({"tracks": [
        {"id": f"youtube:s{i}", "source": "youtube", "title": f"S{i}",
         "artist": "A", "duration_sec": 200} for i in range(20)]})
    assert m.fit(frame) != 999.0
    cold = m.predict_batch(1, ["youtube:coldunknown1"])
    # No catalog row -> honest 0.0, deterministic (no hash noise).
    assert cold["youtube:coldunknown1"] == 0.0
    assert m.predict_batch(1, ["youtube:coldunknown1"]) == cold
    svc.catalog_upsert({"tracks": [{"id": "youtube:coldknown01",
                                    "source": "youtube", "title": "Cold",
                                    "artist": "A", "duration_sec": 200}]})
    known = m.predict_batch(1, ["youtube:coldknown01"])
    assert np.isfinite(known["youtube:coldknown01"]) and abs(known["youtube:coldknown01"]) > 1e-8


def test_service_inbound_interactions_catalog_feedback_prefs():
    from service import MLService
    events = []
    svc = MLService(event_sink=lambda e, d: events.append((e, d)))
    track = {"id": "youtube:abc12345678", "source": "youtube",
             "title": "Song", "artist": "Artist", "duration_sec": 200,
             "url": "https://youtube.com/watch?v=abc12345678"}
    out = svc.interaction_record({"events": [
        {"event_id": "e1", "kind": "TrackStarted", "chat_id": -100,
         "requested_by": 7, "track": track},
        {"event_id": "e2", "kind": "TrackEnded", "chat_id": -100,
         "requested_by": 7, "track": track, "position_sec": 190,
         "duration_sec": 200, "end_reason": "natural"},
        {"event_id": "e2", "kind": "TrackEnded", "chat_id": -100,
         "requested_by": 7, "track": track, "position_sec": 190,
         "duration_sec": 200, "end_reason": "natural"},
    ]})
    assert out == {"applied": 2, "duplicates": 1}
    from config import DB_HISTORY
    from core.database import get_conn
    with get_conn(DB_HISTORY) as conn:
        rows = conn.execute(
            "SELECT song_id, completion_pct, chat_id, end_reason FROM listens "
            "WHERE user_id=7").fetchall()
    assert len(rows) == 1
    assert rows[0]["song_id"] == "youtube:abc12345678"
    assert abs(rows[0]["completion_pct"] - 0.95) < 1e-9
    assert rows[0]["chat_id"] == -100
    # Loop replay capped at partial.
    svc.interaction_record({"events": [
        {"event_id": "e3", "kind": "TrackEnded", "chat_id": -100,
         "requested_by": 7, "track": track, "completion_pct": 1.0,
         "end_reason": "loop_replay"}]})
    with get_conn(DB_HISTORY) as conn:
        pct = conn.execute(
            "SELECT completion_pct FROM listens WHERE event_id='e3'").fetchone()[0]
    assert pct <= 0.79
    # Feedback shared format + dedup.
    fb = svc.feedback({"event_id": "f1", "user_id": 7, "chat_id": -100,
                       "track_id": "abc12345678", "signal": 1,
                       "session_id": "s1", "source": "compass"})
    assert fb["feedback_event"]["track_id"] == "youtube:abc12345678"
    assert svc.feedback({"event_id": "f1", "user_id": 7,
                         "track_id": "youtube:abc12345678",
                         "signal": 1})["status"] == "duplicate"
    # Prefs: anchor must be real catalog track; opt-in dynamic.
    assert svc.prefs({"user_id": 7, "action": "anchor",
                      "track_id": "youtube:abc12345678"})["anchor"] == "youtube:abc12345678"
    from unittest import TestCase
    from service import MlError
    with TestCase().assertRaises(MlError):
        svc.prefs({"user_id": 7, "action": "anchor", "track_id": "owner_mehrama"})
    svc.prefs({"user_id": 7, "action": "push_opt_in", "enabled": True, "chat_id": -100})
    assert svc.opted_in_users("push") == [{"user_id": 7, "chat_id": -100}]
    assert svc.digest({"user_id": 7})["text"]
    assert svc.journal({"user_id": 7})["days"]


def test_seed_rows_excluded_from_recommendations():
    from pipeline.recommender import NeuroSyncPipeline
    from service import MLService
    svc = MLService()
    svc.catalog_upsert({"tracks": [
        {"id": f"youtube:real{i:05d}", "source": "youtube",
         "title": f"Real {i}", "artist": "A", "duration_sec": 200,
         "views": 1000 + i} for i in range(15)]})
    from config import DB_CATALOG
    from core.database import get_conn
    with get_conn(DB_CATALOG) as conn:
        conn.execute(
            "INSERT OR REPLACE INTO songs (song_id,title,channel,duration,"
            "view_count,genre_code,first_seen,last_seen,origin,seed_only) "
            "VALUES ('owner_mehrama','Seed','S',200,99999999,14,0,0,'seed',1)")
    pipe = NeuroSyncPipeline()
    pipe.fit_tfidf()
    recs = pipe.recommend(7, top_k=10)
    assert recs
    assert all(not r["song_id"].startswith("owner_") for r in recs)
    assert all(r["song_id"].startswith("youtube:") for r in recs)


def test_registry_promoted_serving_and_prune():
    import trainer.engine as eng
    from config import MODELS_DIR
    MODELS_DIR.mkdir(parents=True, exist_ok=True)
    # Fake checkpoints: promoted vOLD, newer staging vNEW.
    for name in ("als_vOLD.pkl", "als_vNEW.pkl", "als_vX1.pkl", "als_vX2.pkl"):
        (MODELS_DIR / name).write_bytes(b"not-a-pickle")
    eng.set_registry("prod", "run-old", "vOLD", 0.5)
    eng.set_registry("staging", "run-new", "vNEW", 0.6)
    out = eng.prune_checkpoints(keep_last=1)
    # prod+staging kept regardless of age.
    assert (MODELS_DIR / "als_vOLD.pkl").exists()
    assert (MODELS_DIR / "als_vNEW.pkl").exists()
    assert out["kept_versions"] == ["vNEW", "vOLD"]


if __name__ == "__main__":
    for _name, _fn in sorted(list(globals().items())):
        if _name.startswith("test_"):
            _fn()
            print("ok", _name)
    print("ALL ML UNIT TESTS PASSED")

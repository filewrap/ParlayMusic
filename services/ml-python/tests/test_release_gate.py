"""Offline regressions: no credentials, external audio or production checkpoints."""
import json
import os
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sandbox = tempfile.TemporaryDirectory()
os.environ.update(PARLAY_DATA_DIR=sandbox.name, PARLAY_ML_DATA_DIR=sandbox.name + "/ml",
                  PARLAY_ML_DISCOVERY="0", OPENBLAS_NUM_THREADS="1")
from config import DB_CATALOG, DB_FEEDBACK, DB_HISTORY, DB_RECS, DB_TRAINING, MODELS_DIR
from core.database import bootstrap_all, get_conn
from data.split import fit_tune_holdout, temporal_split
from eval.metrics import evaluate_ranker, should_promote
from service import MLService
from pipeline.recommender import NeuroSyncPipeline
from trainer.engine import rollback_prod, get_registry, set_registry, log_artifact

bootstrap_all()


class TestQualityGate(unittest.TestCase):
    def test_single_row_never_leaks(self):
        row = dict(user_id=1, song_id="youtube:s", timestamp=1., plan_reward=3.)
        train, val, _ = temporal_split([row])
        self.assertFalse({id(x) for x in train} & {id(x) for x in val})
        rows = [{**row,"timestamp":i//2, "song_id":str(i)} for i in range(40)]
        f,t,h,info = fit_tune_holdout(rows)
        self.assertLess(max(r["timestamp"] for r in f), min(r["timestamp"] for r in t))
        self.assertLess(max(r["timestamp"] for r in t), min(r["timestamp"] for r in h))
        self.assertEqual(len(f+t+h),len(rows))
        self.assertEqual(info["frame_hash"], fit_tune_holdout(rows[::-1])[-1]["frame_hash"])
        rows[0]["plan_reward"] = -5
        self.assertNotEqual(info["frame_hash"], fit_tune_holdout(rows)[-1]["frame_hash"])

    def test_quality_gates_and_candidate_order(self):
        rows = [dict(user_id=i, song_id=str(i), plan_reward=1) for i in range(2)]
        cat = {str(i):{} for i in range(20)}
        def rank(uid, cands):
            return sorted(cands, key=lambda s: (s != str(uid),s))
        a = evaluate_ranker(rank, rows, catalog_meta=cat)
        b = evaluate_ranker(lambda u, cs: rank(u,cs)[::-1], rows, catalog_meta=cat)
        self.assertTrue(should_promote(a,{**b,"coverage":a["coverage"]})[0])
        self.assertEqual(a["candidate_fingerprint"],evaluate_ranker(rank,rows[::-1],catalog_meta=cat)["candidate_fingerprint"])
        for bad in ({}, {"error":"no validation positives"}, {**a,"ndcg@10":float("nan")},
                    {**a,"errors":1}, {**a,"n_users_eval":0}, {**a,"candidate_fingerprint":"different"}):
            self.assertFalse(should_promote(bad,b)[0],bad)
        self.assertFalse(should_promote(a,None)[0])
        self.assertFalse(should_promote(a,a)[0])
        broken = evaluate_ranker(lambda u,cs: ["other"], rows, catalog_meta=cat)
        self.assertEqual(broken["errors"],2)
        self.assertFalse(should_promote(broken,b)[0])

    def test_failed_listen_then_successful_retry(self):
        svc = MLService()
        e = dict(event_id="train-retry",kind="TrackEnded",user_id=190,track_id="youtube:track1",
                 started_at=100,duration_sec=20,completion_pct=.9)
        with get_conn(DB_HISTORY) as c:
            c.execute("CREATE TRIGGER temporary_io_failure BEFORE INSERT ON listens BEGIN SELECT RAISE(ABORT,'fixture'); END")
        try:
            with self.assertRaisesRegex(Exception,"fixture"):
                svc.interaction_record(e)
        finally:
            with get_conn(DB_HISTORY) as c:
                c.execute("DROP TRIGGER temporary_io_failure")
        self.assertEqual(svc.interaction_record(e)["applied"],1)
        self.assertEqual(svc.interaction_record(e)["duplicates"],1)
        with get_conn(DB_HISTORY) as c:
            self.assertEqual(c.execute("SELECT COUNT(*) FROM listens WHERE event_id=?",(e["event_id"],)).fetchone()[0],1)

    def test_feedback_persisted_exactly_once_even_after_reply_failure(self):
        pipe = NeuroSyncPipeline()
        svc=MLService(pipeline=pipe)
        e=dict(event_id="fb-retry",user_id=21,chat_id=31,track_id="youtube:track1",signal=-1)
        with patch.object(svc,"_complete",side_effect=RuntimeError("reply interrupted")):
            with self.assertRaises(RuntimeError):
                svc.feedback(e)
        self.assertEqual(svc.feedback(e)["status"],"duplicate")
        with get_conn(DB_FEEDBACK) as c:
            self.assertEqual(c.execute("SELECT COUNT(*) FROM feedback WHERE event_id='fb-retry' AND chat_id=31").fetchone()[0],1)
            self.assertEqual(c.execute("SELECT count FROM dislike_counts WHERE user_id=21").fetchone()[0],1)

    def test_rollback_refuses_missing_bundle(self):
        set_registry("prod","run-missing","missing",.3)
        set_registry("prod","current","current",.6)
        log_artifact("run-missing","als","/not-present-parlay-unittest")
        self.assertEqual(rollback_prod()["status"],"blocked")
        self.assertEqual(get_registry()["run_id"],"current")

    def test_train_lock_excludes_second_owner_and_releases_on_exit(self):
        from trainer.locking import try_acquire, is_locked
        first = try_acquire()
        self.assertIsNotNone(first)
        try:
            self.assertIsNone(try_acquire())
            self.assertTrue(is_locked())
        finally:
            first.close()
        self.assertFalse(is_locked())

    def test_cli_trains_then_exits_no_fake_sessions(self):
        with tempfile.TemporaryDirectory() as tempdir:
            env=dict(os.environ,PARLAY_DATA_DIR=tempdir, PARLAY_ML_DATA_DIR=tempdir+"/ml")
            seed = """
from core.database import bootstrap_all, get_conn
from config import DB_HISTORY
from service import MLService
bootstrap_all()
s=MLService()
for n in range(30):
    s.catalog_upsert({'track':{'id':'file:s'+str(n),'title':'sample clip '+str(n%5),'artist':'Band','genre_code':1+n%8}})
with get_conn(DB_HISTORY) as c:
    for i in range(120):
        c.execute('INSERT INTO listens(user_id,song_id,started_at,completion_pct,source) VALUES(?,?,?,?,?)',
                  (i%4+1,'file:s'+str(i//4),1700000000+i,.95,'manual'))
"""
            subprocess.run([sys.executable,"-c",seed],cwd=ROOT,env=env,check=True,capture_output=True)
            def run(*args):
                return subprocess.run([sys.executable,"main.py",*args],env=env,cwd=ROOT,
                                      text=True,capture_output=True,timeout=60)
            r=run("--light-train")
            self.assertEqual(r.returncode,0,r.stderr)
            summary=json.loads(r.stdout.strip().splitlines()[-1])
            self.assertEqual(summary["eval_scope"],"paired-held-out-candidate-ranking")
            self.assertEqual(summary["n_users_eval"],4)
            self.assertGreater(summary["users_with_distractors"],0)
            deep=run("--deep-train")
            self.assertEqual(deep.returncode,0,deep.stderr)
            detail=json.loads(deep.stdout.strip().splitlines()[-1])
            self.assertEqual(detail["candidate_fingerprint"],summary["candidate_fingerprint"])
            self.assertEqual(detail["n_users_eval"],summary["n_users_eval"])
            self.assertEqual(detail["errors"],0)
            # Point deliberately at a real saved artifact, exercise rollback and
            # compare scores reloaded from disk with the same version's path.
            verify = """
from trainer.engine import TrainingEngine,set_registry,rollback_prod,prune_checkpoints
from core.database import get_conn
from config import DB_TRAINING
with get_conn(DB_TRAINING) as c:
    rows=c.execute("SELECT run_id,model_version FROM registry_history WHERE key='staging' ORDER BY updated_at ASC").fetchall()
old,new=rows
for r in (old,new):
    set_registry("prod",r["run_id"],r["model_version"],.1)
result=rollback_prod()
assert result['status']=='rolled-back' and result['to_run']==old['run_id'], result
disk=TrainingEngine().load_max_bundle()
expected=TrainingEngine()
expected._load_version(old['model_version'])
assert disk['als'].predict_batch(1,['file:s1'])==expected.als.predict_batch(1,['file:s1'])
assert disk['als'].version==old['model_version']
"""
            verified=subprocess.run([sys.executable,"-c",verify],env=env,cwd=ROOT,text=True,capture_output=True)
            self.assertEqual(verified.returncode,0,verified.stderr)
            self.assertFalse(Path(tempdir,"parlay-ml.sock").exists())
            self.assertFalse(list(Path(tempdir).rglob("top200_*.json")))
            import sqlite3
            with sqlite3.connect(str(Path(tempdir,"ml","store","recommendations.db"))) as db:
                self.assertEqual(db.execute("SELECT COUNT(*) FROM recommendation_sessions").fetchone()[0],0)


if __name__=="__main__":
    unittest.main()

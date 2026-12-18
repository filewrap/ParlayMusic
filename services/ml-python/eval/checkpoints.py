"""Frozen candidate-ranking comparison, not a claim about live discovery.

Both checkpoints go through the serving scorer, MMR and hard rules. Online
listens/feedback for the held-out period must not be features of either one.
"""
from collections import Counter, defaultdict

from models.bandit_content import TFIDFContentScorer
from pipeline.recommender import NeuroSyncPipeline


class Snapshot:
    def __init__(self, catalog, history):
        self.catalog = catalog
        self.tfidf = TFIDFContentScorer()
        self.tfidf.fit(list(catalog.values()))
        self.listens = defaultdict(list)
        self.feedback = {}
        self.repeats = defaultdict(Counter)
        self.profiles = {}
        end = max((r["timestamp"] for r in history), default=0)
        for r in sorted(history, key=lambda r: r["timestamp"], reverse=True):
            u, s = int(r["user_id"]), r["song_id"]
            if r.get("source") == "listen":
                if len(self.listens[u]) < 200:
                    self.listens[u].append(r)
                if r["timestamp"] >= end - 7*86400:
                    self.repeats[u][s] += 1
            elif r.get("source") == "feedback":
                self.feedback.setdefault((u, s), 2/3 if r["plan_reward"] > 0 else 1/3)

    def inputs(self, u, ids):
        if u not in self.profiles:
            self.profiles[u] = self.tfidf.profile_from_rows(self.listens[u])
        return {"candidates": [self.catalog[s] for s in ids],
                "content": self.tfidf.score_profile(self.profiles[u], ids),
                "repeats": self.repeats[u],
                "bandit": {s: self.feedback.get((u,s), .5) for s in ids}}


def checkpoint_ranker(bundle, snap, k=10):
    pipe = NeuroSyncPipeline(bundle.get("svd"), bundle.get("ncf"), bundle)
    def predict(uid, ids):
        results = pipe.recommend(uid, top_k=k, exploration_slots=3, use_precompute=False,
                                 evaluation=snap.inputs(uid, ids))
        return [r["song_id"] for r in results]
    return predict

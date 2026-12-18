# NeuroSync release checks

The CLI training flags run one job and exit. They do not take over the running
socket. The scheduler only switches the serving bundle through the production
registry. A process-level file lock serializes training and rollback; a process
exit releases the lock. Stop any instance running an older lock implementation
before rolling out this version.

Training separates chronological **fit**, **blender tuning**, and **held-out
evaluation** observations. Tied timestamps stay together. Both the candidate
and incumbent pass through the same serving scorer and reranker over the same
sampled candidate sets; the first challenger competes with the untrained
fallback. User-history features come from the fit split, not later listens.
The evaluation uses one catalog snapshot and the current hard preferences;
it tests ranking, not historical catalog reconstruction, discovery recall,
or live user satisfaction. Synthetic bootstrap cannot promote a model.

Reason to keep staging: missing or invalid metrics, predictor errors, fewer
than two evaluated users, any user without a distractor, different candidate
sets, a non-improving NDCG@10, or a relative coverage loss above 5%. Two
users is a plumbing minimum, not evidence of statistical significance. The
training summary reports the sample count, candidate fingerprint, incumbent
score, and decision. An empty production registry is not permission to
promote an untested model.

A rejected run must not replace active blend weights, MMR embeddings, or
checkpoint files. Keep the previous production version when pruning; refuse
rollback if its required artifacts are missing or unreadable. Both playback
and feedback use effect-local SQLite receipts for their durable training
signals. Historical receipts are honored; a lost event from an earlier
version cannot be reconstructed from an ID alone.

From this directory, run `python tests/test_ml_service.py` and
`python tests/test_release_gate.py -q`. The latter creates isolated temp
databases and exercises the actual light/deep training commands, reload and
rollback. No production history or network access is needed. The optional
Torch profile and real broker/Telegram transport require separate validation.

"""Scoped Compass entrypoint: ``python -m compass``.

Standalone mode only (worker owns the ml socket). When the
ml-python top level owns the socket, it imports CompassWorker and
routes compass.* actions in-process instead — see INTEGRATION.md.
Run from services/ml-python/ so the compass package resolves.
"""

import asyncio

from .worker import run_standalone

if __name__ == "__main__":
    asyncio.run(run_standalone())

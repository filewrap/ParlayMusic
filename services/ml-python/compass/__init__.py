"""Opt-in Compass recommendation subsystem (unification step 5).

Ported whole from Parlay's ml/ package: NumPy BPR ranker, hourly
chart->train->deliver scheduler, quiet hours, exposure-bound
feedback. Runs inside services/ml-python/; delivery goes through
the backend-go broker to the core rich card — no Telegram token
here. See INTEGRATION.md for the contract with the ml top level
and the backend broker.
"""

from .service import CompassService
from .worker import CompassActionError, CompassSocketServer, CompassWorker

__all__ = [
    "CompassActionError",
    "CompassService",
    "CompassSocketServer",
    "CompassWorker",
]

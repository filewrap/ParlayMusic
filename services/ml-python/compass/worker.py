"""Compass worker: the ml-python side of the Compass broker contract.

Compass runs inside the ml-python service (unification step 5). It
holds no Telegram token and never sends to Telegram: the backend-go
broker (internal/compass) is its only client, and recommendation
delivery goes worker -> broker -> core-cpp rich card, the single
push surface shared with Parlay-ML (no double-push).

Two integration modes, same action handler:

1. In-process (preferred once services/ml-python/ top level lands):
   the ml service constructs CompassWorker, routes every
   ``compass.*`` action to ``await worker.handle_action(action,
   payload)``, forwards ``compass.delivery_result``, and registers
   an event sink with ``worker.set_event_sink(sink)`` where
   ``sink(event_name, data)`` is awaited for ``CompassDelivery``
   events. The sink must hand the event to the backend broker,
   which asks core to DM the rich card and then calls back
   ``compass.delivery_result``.

2. Standalone (scoped entrypoint, ``python -m compass``): the worker
   owns a Unix socket (default ``data/parlay-ml.sock``, the ml
   service socket from DESIGN-UNIFY §6) speaking the same
   length-prefixed JSON envelope as core<->backend
   (contracts/uds-protocol.md): 4-byte little-endian length + UTF-8
   JSON; requests ``{type, request_id, action, payload}``, responses
   ``{type, request_id, ok, data|error{code,message}}``, events
   ``{type:"event", event, data}``.

Actions (payload -> data):
  compass.ping            {} -> {service, model_version}
  compass.prefs.set       {user_id, enabled, count?, quiet_start?,
                           quiet_end?, timezone?} -> {preference}
  compass.prefs.get       {user_id} -> {preference|null}
  compass.recommend       {user_id, limit?} -> {items:[{id,title,
                           source_url,score,reason,model_version}]}
                           (exposes the items, Parlay semantics)
  compass.feedback        {user_id, track_id, positive, event_id}
                           -> {accepted} (exposure-bound, idempotent)
  compass.event           {user_id, track_id, event_type, event_id,
                           context?, track?{title,artist,source_url,
                           tags}} -> {accepted}
  compass.track.ingest    {track_id, title, artist?, source_url?,
                           tags?, source?, rights_note?} -> {ok}
  compass.reset           {user_id} -> {ok}
  compass.delete          {user_id} -> {ok} (retrains, purges artifacts)
  compass.train           {} -> training metrics
  compass.status          {user_id?} -> {model_version, preference?}
  compass.delivery_result {delivery_id, ok, blocked?} -> {resolved}

Delivery event (worker -> broker):
  CompassDelivery {delivery_id, user_id, title, items}
The broker/core answer with compass.delivery_result. ``blocked``
(or ok=false) disables the user, exactly as Parlay's companion bot
returning False/"blocked" did. No answer within the ack timeout
keeps the user enabled (the outcome is unknown, not a block) and is
logged; the exposed items are not re-sent that hour.

Shared feedback: the broker appends every feedback/play event to
its bbolt feedback outbox (the one event stream feeding both
Compass and Parlay-ML) before forwarding here; this worker only
consumes its copy. See INTEGRATION.md.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import secrets
import struct
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import Any

from .service import CompassService

log = logging.getLogger(__name__)

MAX_FRAME_BYTES = 16 * 1024 * 1024
EventSink = Callable[[str, dict[str, Any]], Awaitable[None]]


class CompassActionError(Exception):
    """An action failure with a contract error code."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


class CompassWorker:
    """Owns one CompassService plus its scheduler and delivery acks."""

    def __init__(
        self,
        service: CompassService,
        *,
        delivery_ack_timeout: float = 120.0,
    ) -> None:
        self.service = service
        self._ack_timeout = delivery_ack_timeout
        self._sink: EventSink | None = None
        self._pending: dict[str, asyncio.Future[str]] = {}

    @classmethod
    def from_env(cls) -> CompassWorker:
        service = CompassService(
            os.environ.get("COMPASS_DB_PATH", "data/compass.sqlite3"),
            os.environ.get("COMPASS_MODEL_DIR", "data/compass-models"),
            os.environ.get("YOUTUBE_API_KEY") or None,
        )
        region = os.environ.get("COMPASS_CHART_REGION", "").strip()
        if region:
            service.collector.region = region
        timeout = float(os.environ.get("COMPASS_DELIVERY_ACK_SEC", "120"))
        return cls(service, delivery_ack_timeout=timeout)

    def set_event_sink(self, sink: EventSink | None) -> None:
        """Register where CompassDelivery events go (broker connection)."""
        self._sink = sink

    @property
    def delivery_available(self) -> bool:
        return self._sink is not None

    async def start(self) -> None:
        await self.service.start(
            deliver=self._deliver,
            delivery_available=lambda: self.delivery_available,
        )

    async def stop(self) -> None:
        await self.service.stop()
        for future in self._pending.values():
            if not future.done():
                future.set_result("unknown")
        self._pending.clear()

    async def _deliver(
        self, user_id: str, title: str, items: list[dict[str, Any]]
    ) -> bool | str:
        sink = self._sink
        if sink is None:
            # Scheduler checks availability before exposing; this is
            # only the race where the broker dropped mid-hour. Keep
            # the user enabled: unknown is not blocked.
            log.warning("compass delivery for %s with no broker connected", user_id)
            return True
        delivery_id = secrets.token_hex(8)
        future: asyncio.Future[str] = asyncio.get_running_loop().create_future()
        self._pending[delivery_id] = future
        try:
            await sink(
                "CompassDelivery",
                {
                    "delivery_id": delivery_id,
                    "user_id": user_id,
                    "title": title,
                    "items": items,
                },
            )
            result = await asyncio.wait_for(future, timeout=self._ack_timeout)
        except TimeoutError:
            log.warning(
                "compass delivery %s for %s unacknowledged after %.0fs; "
                "keeping user enabled",
                delivery_id,
                user_id,
                self._ack_timeout,
            )
            return True
        except Exception:
            log.exception("compass delivery sink failed for %s", user_id)
            return True
        finally:
            self._pending.pop(delivery_id, None)
        if result == "blocked":
            return "blocked"
        return result == "ok"

    # --- action dispatch -------------------------------------------------
    async def handle_action(
        self, action: str, payload: dict[str, Any] | None
    ) -> dict[str, Any]:
        """Run one compass.* action; raises CompassActionError on failure."""
        body = payload or {}
        if not isinstance(body, dict):
            raise CompassActionError("bad_request", "payload must be an object")
        try:
            handler = self._HANDLERS.get(action)
            if handler is None:
                raise CompassActionError("not_found", f"unknown action {action}")
            return await handler(self, body)
        except CompassActionError:
            raise
        except (ValueError, TypeError, KeyError) as error:
            raise CompassActionError("bad_request", str(error)) from error

    async def _ping(self, _body: dict[str, Any]) -> dict[str, Any]:
        return {"service": "compass", "model_version": self.service.ranker.version}

    async def _prefs_set(self, body: dict[str, Any]) -> dict[str, Any]:
        user_id = str(body["user_id"])
        await asyncio.to_thread(
            self.service.set_preferences,
            user_id,
            bool(body.get("enabled", False)),
            int(body.get("count", 10)),
            body.get("quiet_start"),
            body.get("quiet_end"),
            str(body.get("timezone", "UTC")),
        )
        return {"preference": await asyncio.to_thread(self.service.preference, user_id)}

    async def _prefs_get(self, body: dict[str, Any]) -> dict[str, Any]:
        user_id = str(body["user_id"])
        return {"preference": await asyncio.to_thread(self.service.preference, user_id)}

    async def _recommend(self, body: dict[str, Any]) -> dict[str, Any]:
        items = await asyncio.to_thread(
            self.service.recommend, str(body["user_id"]), int(body.get("limit", 10))
        )
        return {"items": items}

    async def _feedback(self, body: dict[str, Any]) -> dict[str, Any]:
        accepted = await asyncio.to_thread(
            self.service.feedback,
            str(body["user_id"]),
            str(body["track_id"]),
            bool(body["positive"]),
            str(body["event_id"]),
        )
        return {"accepted": bool(accepted)}

    async def _event(self, body: dict[str, Any]) -> dict[str, Any]:
        track = body.get("track")
        if isinstance(track, dict) and track.get("title"):
            await asyncio.to_thread(
                self.service.ingest_track,
                str(body["track_id"]),
                str(track["title"]),
                str(track.get("artist", "")),
                str(track.get("source_url", "")),
                list(track.get("tags") or []),
                str(track.get("source", "manual")),
                track.get("rights_note"),
            )
        context = body.get("context")
        accepted = await asyncio.to_thread(
            self.service.record_event,
            str(body["user_id"]),
            str(body["track_id"]),
            str(body["event_type"]),
            str(body["event_id"]),
            context if isinstance(context, dict) else {},
        )
        return {"accepted": bool(accepted)}

    async def _track_ingest(self, body: dict[str, Any]) -> dict[str, Any]:
        await asyncio.to_thread(
            self.service.ingest_track,
            str(body["track_id"]),
            str(body["title"]),
            str(body.get("artist", "")),
            str(body.get("source_url", "")),
            list(body.get("tags") or []),
            str(body.get("source", "manual")),
            body.get("rights_note"),
        )
        return {"ok": True}

    async def _reset(self, body: dict[str, Any]) -> dict[str, Any]:
        await asyncio.to_thread(self.service.reset_user, str(body["user_id"]))
        return {"ok": True}

    async def _delete(self, body: dict[str, Any]) -> dict[str, Any]:
        await asyncio.to_thread(self.service.delete_user, str(body["user_id"]))
        return {"ok": True}

    async def _train(self, _body: dict[str, Any]) -> dict[str, Any]:
        return await asyncio.to_thread(self.service.train)

    async def _status(self, body: dict[str, Any]) -> dict[str, Any]:
        user_id = body.get("user_id")
        return await asyncio.to_thread(
            self.service.status, str(user_id) if user_id else None
        )

    async def _delivery_result(self, body: dict[str, Any]) -> dict[str, Any]:
        delivery_id = str(body.get("delivery_id", ""))
        future = self._pending.get(delivery_id)
        if future is None or future.done():
            return {"resolved": False}
        if body.get("blocked"):
            future.set_result("blocked")
        elif body.get("ok"):
            future.set_result("ok")
        else:
            future.set_result("failed")
        return {"resolved": True}

    _HANDLERS: dict[str, Callable[..., Awaitable[dict[str, Any]]]] = {
        "compass.ping": _ping,
        "compass.prefs.set": _prefs_set,
        "compass.prefs.get": _prefs_get,
        "compass.recommend": _recommend,
        "compass.feedback": _feedback,
        "compass.event": _event,
        "compass.track.ingest": _track_ingest,
        "compass.reset": _reset,
        "compass.delete": _delete,
        "compass.train": _train,
        "compass.status": _status,
        "compass.delivery_result": _delivery_result,
    }


# --- standalone UDS server (scoped entrypoint) ---------------------------

def encode_frame(payload: bytes) -> bytes:
    if not payload or len(payload) > MAX_FRAME_BYTES:
        raise ValueError("frame size out of range")
    return struct.pack("<I", len(payload)) + payload


async def _read_frame(reader: asyncio.StreamReader) -> bytes | None:
    header = await reader.readexactly(4)
    (length,) = struct.unpack("<I", header)
    if length == 0 or length > MAX_FRAME_BYTES:
        raise ValueError(f"invalid frame length {length}")
    return await reader.readexactly(length)


class CompassSocketServer:
    """Length-prefixed JSON envelope server for standalone mode.

    One broker connection is expected; a new connection replaces the
    event sink (the broker reconnects with backoff, same rule as the
    core<->backend socket).
    """

    def __init__(self, worker: CompassWorker, socket_path: str | Path) -> None:
        self.worker = worker
        self.socket_path = Path(socket_path)
        self._server: asyncio.AbstractServer | None = None
        self._writers: set[asyncio.StreamWriter] = set()

    async def start(self) -> None:
        self.socket_path.parent.mkdir(parents=True, exist_ok=True)
        self.socket_path.unlink(missing_ok=True)
        self._server = await asyncio.start_unix_server(
            self._handle, path=str(self.socket_path)
        )
        os.chmod(self.socket_path, 0o600)

    async def stop(self) -> None:
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()
            self._server = None
        for writer in list(self._writers):
            writer.close()
        self.worker.set_event_sink(None)
        self.socket_path.unlink(missing_ok=True)

    async def _handle(
        self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
    ) -> None:
        self._writers.add(writer)
        write_lock = asyncio.Lock()

        async def send(obj: dict[str, Any]) -> None:
            async with write_lock:
                writer.write(encode_frame(json.dumps(obj).encode("utf-8")))
                await writer.drain()

        async def sink(event: str, data: dict[str, Any]) -> None:
            await send({"type": "event", "event": event, "data": data})

        self.worker.set_event_sink(sink)
        try:
            while True:
                try:
                    raw = await _read_frame(reader)
                except (asyncio.IncompleteReadError, ValueError):
                    return
                if raw is None:
                    return
                try:
                    envelope = json.loads(raw)
                except json.JSONDecodeError:
                    return
                if envelope.get("type") != "request":
                    continue
                request_id = envelope.get("request_id")
                # Dispatch concurrently: a delivery_result must be
                # answerable while other actions run, and the hourly
                # delivery waits on it from the scheduler task.
                asyncio.create_task(self._dispatch(envelope, request_id, send))
        finally:
            self._writers.discard(writer)
            writer.close()
            if not self._writers:
                self.worker.set_event_sink(None)

    async def _dispatch(
        self,
        envelope: dict[str, Any],
        request_id: Any,
        send: Callable[[dict[str, Any]], Awaitable[None]],
    ) -> None:
        action = str(envelope.get("action", ""))
        try:
            data = await self.worker.handle_action(action, envelope.get("payload"))
            await send(
                {"type": "response", "request_id": request_id, "ok": True, "data": data}
            )
        except CompassActionError as error:
            await send(
                {
                    "type": "response",
                    "request_id": request_id,
                    "ok": False,
                    "error": {"code": error.code, "message": error.message},
                }
            )
        except Exception:
            log.exception("compass action %s failed", action)
            await send(
                {
                    "type": "response",
                    "request_id": request_id,
                    "ok": False,
                    "error": {"code": "internal", "message": "compass worker error"},
                }
            )


async def run_standalone() -> None:
    """Scoped entrypoint: worker + socket + hourly scheduler."""
    logging.basicConfig(level=logging.INFO)
    worker = CompassWorker.from_env()
    socket_path = os.environ.get("COMPASS_SOCK", "data/parlay-ml.sock")
    server = CompassSocketServer(worker, socket_path)
    await server.start()
    await worker.start()
    log.info("compass worker listening on %s", socket_path)
    try:
        await asyncio.Event().wait()
    finally:
        await worker.stop()
        await server.stop()

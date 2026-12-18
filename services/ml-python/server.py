"""server.py — UDS listener for ml-python (DESIGN-UNIFY §6).

One process hosts BOTH rankers (step 6 merge): ml.* / interaction /
catalog actions go to MLService, compass.* actions route in-process
to compass.CompassWorker.handle_action (compass/INTEGRATION.md), and
CompassDelivery events forward over this same connection to the
backend broker. The event sink is registered only while the backend
is connected, so the Compass scheduler skips delivery (no burned
exposures) when no broker is listening.

Same length-prefixed JSON envelope as core<->backend
(contracts/uds-protocol.md): 4-byte little-endian length + UTF-8 JSON.
Requests {type:"request", request_id, action, payload} are answered
{type:"response", request_id, ok, data|error{code,message}}; ML
pushes {type:"event", event, chat_id, data} on the same connection.
backend-go is the sole client; one connection at a time, a new one
replaces the old (backend reconnects with backoff).
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import struct
from pathlib import Path

from compass import CompassActionError
from service import MLService, MlError

logger = logging.getLogger("parlay.ml.server")
MAX_FRAME = 16 * 1024 * 1024
# Actions that can block for minutes (audio fetch+analyze): run in an
# executor so the socket stays responsive; completion also arrives
# as an MlListenDone event.
_SLOW = {"ml.listen_to"}


def encode_frame(payload: bytes) -> bytes:
    if not payload or len(payload) > MAX_FRAME:
        raise ValueError("frame size out of bounds")
    return struct.pack("<I", len(payload)) + payload


class MlServer:
    def __init__(self, service: MLService, socket_path: Path, compass=None):
        self.service = service
        # CompassWorker or None (Compass failed to start: compass.*
        # answers not_found honestly, ml.* keeps serving).
        self.compass = compass
        self.socket_path = Path(socket_path)
        self._writer: asyncio.StreamWriter | None = None
        self._write_lock = asyncio.Lock()
        self._server: asyncio.AbstractServer | None = None
        service.set_event_sink(self._emit_threadsafe)
        self._loop: asyncio.AbstractEventLoop | None = None

    def _emit_threadsafe(self, event: str, data: dict) -> None:
        if self._loop is None:
            raise RuntimeError("ml server not running")
        asyncio.run_coroutine_threadsafe(self.emit(event, data), self._loop)

    async def emit(self, event: str, data: dict) -> bool:
        writer = self._writer
        if writer is None:
            # Backend down: push events are dropped, never queued —
            # the next hourly cycle re-renders from fresh state.
            logger.warning("event %s dropped: backend not connected", event)
            return False
        try:
            chat_id = int(data.get("chat_id") or data.get("user_id") or 0)
        except (TypeError, ValueError):
            chat_id = 0
        frame = encode_frame(json.dumps({
            "type": "event", "event": event,
            "chat_id": chat_id, "data": data,
        }).encode())
        async with self._write_lock:
            writer.write(frame)
            await writer.drain()
        return True

    async def _compass_sink(self, event: str, data: dict) -> None:
        # CompassDelivery -> backend broker over this connection.
        # Raise when undeliverable so the worker keeps the user
        # enabled (unknown outcome is not a block).
        if not await self.emit(event, data):
            raise RuntimeError("backend broker not connected")

    async def start(self) -> None:
        self._loop = asyncio.get_running_loop()
        self.socket_path.parent.mkdir(parents=True, exist_ok=True)
        try:
            self.socket_path.unlink()
        except FileNotFoundError:
            pass
        self._server = await asyncio.start_unix_server(
            self._handle, path=str(self.socket_path))
        os.chmod(self.socket_path, 0o600)
        logger.info("ml-python listening on %s", self.socket_path)

    async def stop(self) -> None:
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()
        try:
            self.socket_path.unlink()
        except FileNotFoundError:
            pass

    async def _handle(self, reader: asyncio.StreamReader,
                      writer: asyncio.StreamWriter) -> None:
        if self._writer is not None:
            self._writer.close()  # sole client: new conn replaces old
        self._writer = writer
        if self.compass is not None:
            self.compass.set_event_sink(self._compass_sink)
        try:
            while True:
                header = await reader.readexactly(4)
                (length,) = struct.unpack("<I", header)
                if length == 0 or length > MAX_FRAME:
                    logger.warning("bad frame length %d; dropping conn", length)
                    return
                payload = await reader.readexactly(length)
                try:
                    env = json.loads(payload)
                except Exception:
                    continue
                if env.get("type") != "request":
                    continue
                asyncio.create_task(self._dispatch(env, writer))
        except (asyncio.IncompleteReadError, ConnectionResetError):
            pass
        finally:
            if self._writer is writer:
                self._writer = None
                if self.compass is not None:
                    # No broker: scheduler skips delivery instead of
                    # exposing picks nobody can receive.
                    self.compass.set_event_sink(None)
            writer.close()

    async def _dispatch(self, env: dict, writer: asyncio.StreamWriter) -> None:
        request_id = env.get("request_id", 0)
        action = str(env.get("action") or "")
        payload = env.get("payload") or {}
        try:
            if action.startswith("compass."):
                if self.compass is None:
                    raise MlError("not_found",
                                  "compass worker not running in ml-python")
                try:
                    data = await self.compass.handle_action(action, payload)
                except CompassActionError as e:
                    raise MlError(e.code, e.message) from e
            elif action in _SLOW:
                loop = asyncio.get_running_loop()
                data = await loop.run_in_executor(
                    None, lambda: self.service.dispatch(action, payload))
            else:
                data = self.service.dispatch(action, payload)
            resp = {"type": "response", "request_id": request_id,
                    "ok": True, "data": data}
        except MlError as e:
            resp = {"type": "response", "request_id": request_id, "ok": False,
                    "error": {"code": e.code, "message": e.message}}
        except Exception as e:
            logger.exception("ml action %s failed", action)
            resp = {"type": "response", "request_id": request_id, "ok": False,
                    "error": {"code": "internal", "message": str(e)}}
        frame = encode_frame(json.dumps(resp, default=str).encode())
        async with self._write_lock:
            try:
                writer.write(frame)
                await writer.drain()
            except ConnectionResetError:
                pass

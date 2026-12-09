"""Step 6 merge: compass.* routes in-process in MlServer, and the
CompassDelivery sink is registered only while a backend is connected."""
import asyncio
import json
import os
import struct
import sys
import tempfile

os.environ.setdefault("PARLAY_DATA_DIR", tempfile.mkdtemp(prefix="parlay-ml-test-"))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


class FakeService:
    def set_event_sink(self, sink):
        self.sink = sink

    def dispatch(self, action, payload):
        return {"service": "ml", "action": action}


class FakeCompass:
    def __init__(self):
        self.sink = None
        self.calls = []

    def set_event_sink(self, sink):
        self.sink = sink

    async def handle_action(self, action, payload):
        self.calls.append((action, payload))
        if action == "compass.ping":
            return {"service": "compass", "model_version": "test"}
        from compass import CompassActionError
        raise CompassActionError("not_found", f"unknown action {action}")


def _frame(obj):
    raw = json.dumps(obj).encode()
    return struct.pack("<I", len(raw)) + raw


async def _read(reader):
    header = await reader.readexactly(4)
    (length,) = struct.unpack("<I", header)
    return json.loads(await reader.readexactly(length))


def test_compass_routing_and_sink_lifecycle():
    from server import MlServer

    async def run():
        sock = os.path.join(tempfile.mkdtemp(), "ml.sock")
        compass = FakeCompass()
        server = MlServer(FakeService(), sock, compass=compass)
        await server.start()
        try:
            assert compass.sink is None  # no backend yet: skip delivery
            reader, writer = await asyncio.open_unix_connection(sock)
            await asyncio.sleep(0.05)
            assert compass.sink is not None
            writer.write(_frame({"type": "request", "request_id": 1,
                                 "action": "compass.ping", "payload": {}}))
            resp = await _read(reader)
            assert resp["ok"] and resp["data"]["service"] == "compass", resp
            writer.write(_frame({"type": "request", "request_id": 2,
                                 "action": "ml.ping", "payload": {}}))
            resp = await _read(reader)
            assert resp["ok"] and resp["data"]["service"] == "ml", resp
            writer.write(_frame({"type": "request", "request_id": 3,
                                 "action": "compass.nope", "payload": {}}))
            resp = await _read(reader)
            assert not resp["ok"] and resp["error"]["code"] == "not_found", resp
            # CompassDelivery forwards over the same connection.
            await compass.sink("CompassDelivery",
                               {"delivery_id": "d1", "user_id": "7", "items": []})
            event = await _read(reader)
            assert event["type"] == "event" and event["event"] == "CompassDelivery"
            assert event["chat_id"] == 7, event
            writer.close()
            await asyncio.sleep(0.1)
            assert compass.sink is None  # backend gone: sink cleared
        finally:
            await server.stop()

    asyncio.run(run())

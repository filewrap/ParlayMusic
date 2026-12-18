#!/usr/bin/env python3
"""mcp_server.py — the Gate, speaking MCP over stdio. No new deps.

Lets any MCP-capable agent touch Parlay-ML: status, recommend, feel,
dossiers, listening, library, grounding brief. Hand-rolled JSON-RPC
(minimal MCP subset: initialize, tools/list, tools/call, ping).

Run:  python mcp_server.py  (thin proxy to the ml-python UDS socket;
falls back to an in-process promoted pipeline only if the daemon is down)
Test: echo '<json>' | python mcp_server.py
"""

import json
import os
import sys
import traceback

os.chdir(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

PROTOCOL = "2024-11-05"

_pipeline = None
_service = None


def _socket_call(action: str, payload: dict):
    """Proxy one action to the running ml-python daemon over its UDS
    socket (same envelope as backend-go). Returns None if the daemon
    is not reachable, so the caller can fall back in-process."""
    import socket as _sock
    import struct as _struct
    try:
        from config import SOCKET_PATH
        path = str(SOCKET_PATH)
    except Exception:
        return None
    try:
        with _sock.socket(_sock.AF_UNIX, _sock.SOCK_STREAM) as c:
            c.settimeout(120)
            c.connect(path)
            body = json.dumps({"type": "request", "request_id": 1,
                               "action": action, "payload": payload}).encode()
            c.sendall(_struct.pack("<I", len(body)) + body)
            while True:
                header = b""
                while len(header) < 4:
                    chunk = c.recv(4 - len(header))
                    if not chunk:
                        return None
                    header += chunk
                (length,) = _struct.unpack("<I", header)
                data = b""
                while len(data) < length:
                    chunk = c.recv(length - len(data))
                    if not chunk:
                        return None
                    data += chunk
                env = json.loads(data)
                if env.get("type") == "response":
                    if env.get("ok"):
                        return env.get("data")
                    raise ValueError(env.get("error", {}).get("message", "ml error"))
                # events on the shared socket are not MCP answers; skip
    except (OSError, ConnectionError):
        return None


def _ensure_service():
    global _service
    if _service is not None:
        return _service
    from core.database import bootstrap_all
    bootstrap_all()
    from trainer.engine import TrainingEngine, get_registry
    from pipeline.recommender import NeuroSyncPipeline
    from service import MLService
    e = TrainingEngine()
    svd, ncf = e.load_promoted()
    bundle = {"als": e.als, "feature_mf": e.feature_mf,
              "retrievers": e.retrievers, "sequence": e.sequence,
              "two_tower": e.two_tower, "blender": e.blender}
    p = NeuroSyncPipeline(svd, ncf, bundle)
    version = (get_registry("prod") or {}).get("model_version") or "v0"
    p.set_models(svd, ncf, version=version, max_bundle=bundle)
    p.fit_tfidf()
    _service = MLService(pipeline=p, trainer=e)
    return _service


TOOLS = [
    {"name": "status", "description": "Ops truth: daemon, job runs, prod/staging, pools, disk.",
     "inputSchema": {"type": "object", "properties": {}}},
    {"name": "recommend", "description": "Top-10 for a user, with whys. Loads models on first call (~30s).",
     "inputSchema": {"type": "object", "properties": {
         "user_id": {"type": "integer"}, "mood": {"type": "string"}, "top_k": {"type": "integer"}},
         "required": ["user_id"]}},
    {"name": "feel_like", "description": "Songs that FEEL like a heard track or mood. Pure measured affect.",
     "inputSchema": {"type": "object", "properties": {
         "song_id": {"type": "string"}, "mood": {"type": "string"}, "limit": {"type": "integer"}}}},
    {"name": "dossier", "description": "Full hearing of one track: measured profile, arc, caption, kin.",
     "inputSchema": {"type": "object", "properties": {"song_id": {"type": "string"}},
                     "required": ["song_id"]}},
    {"name": "listen_to", "description": "Ask the machine to hear a new song (title + artist).",
     "inputSchema": {"type": "object", "properties": {"title": {"type": "string"},
                                                     "artist": {"type": "string"}},
                     "required": ["title"]}},
    {"name": "heard_library", "description": "Every heard track with profile + caption.",
     "inputSchema": {"type": "object", "properties": {}}},
    {"name": "agent_brief", "description": "Prompt-ready grounding in measured affect. Never invent feelings.",
     "inputSchema": {"type": "object", "properties": {}}},
]


def _text(data) -> dict:
    return {"content": [{"type": "text", "text": json.dumps(data, indent=2, default=str)}]}


_TOOL_ACTIONS = {
    "status": "ml.status", "recommend": "ml.recommend",
    "feel_like": "ml.feel_like", "dossier": "ml.dossier",
    "listen_to": "ml.listen_to", "heard_library": "ml.heard_library",
    "agent_brief": "ml.agent_brief",
}


def call_tool(name: str, args: dict) -> dict:
    action = _TOOL_ACTIONS.get(name)
    if action is None:
        raise ValueError(f"unknown tool: {name}")
    payload = dict(args or {})
    if "song_id" in payload and "track_id" not in payload:
        payload["track_id"] = payload["song_id"]
    data = _socket_call(action, payload)
    if data is None:  # daemon down: in-process promoted pipeline
        data = _ensure_service().dispatch(action, payload)
    if name == "agent_brief" and isinstance(data, dict):
        return {"content": [{"type": "text", "text": data.get("brief", "")}]}
    return _text(data)


def handle(msg: dict):
    mid = msg.get("id")
    method = msg.get("method", "")

    def _ok(result):
        return {"jsonrpc": "2.0", "id": mid, "result": result}

    def _err(code: int, message: str):
        return {"jsonrpc": "2.0", "id": mid, "error": {"code": code, "message": message}}

    try:
        if method == "initialize":
            return _ok({"protocolVersion": PROTOCOL,
                        "capabilities": {"tools": {}},
                        "serverInfo": {"name": "parlay-ml", "version": "1.0"}})
        if method == "ping":
            return _ok({})
        if method == "tools/list":
            return _ok({"tools": TOOLS})
        if method == "tools/call":
            params = msg.get("params", {})
            try:
                return _ok(call_tool(params.get("name", ""), params.get("arguments", {}) or {}))
            except Exception as e:
                return _err(-32000, f"tool failed: {e}")
        return _err(-32601, f"unknown method: {method}")
    except Exception:
        return _err(-32603, traceback.format_exc(limit=3))


def main() -> None:
    stdin = sys.stdin
    for line in stdin:
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError:
            continue
        if msg.get("method", "").startswith("notifications/"):
            continue
        sys.stdout.write(json.dumps(handle(msg), default=str) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()

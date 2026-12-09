"""identity.py — canonical track identity for the unified stack.

ML historically keyed songs by bare YouTube video_id. ParlayMusic
tracks are source-scoped, so the canonical ML id is ``<source>:<id>``
(e.g. ``youtube:dQw4w9WgXcQ``, ``spotify:4uLU6hMCjMI75M1A2tKUQC``).
Seed namespaces (``owner_*``, ``preview:*``, ``synthetic:*``,
``seed:*``) are taste/training seeds only: they are excluded from
recommendations and must never reach core as playable tracks.
Cross-source same-song merging is out of scope (DESIGN-UNIFY §13.4).
"""

from __future__ import annotations

import re

SOURCES = {
    "youtube", "spotify", "netease", "deezer", "jiosaavn",
    "soundcloud", "radio", "file", "lemonic", "navidrome",
}
SEED_PREFIXES = ("owner_", "preview:", "synthetic:", "seed:", "_selftest")
_YT_ID = re.compile(r"^[A-Za-z0-9_-]{6,20}$")


def is_seed_id(song_id: str) -> bool:
    s = str(song_id or "")
    return s.startswith(SEED_PREFIXES)


def split_canonical(song_id: str) -> tuple[str, str]:
    """(source, native_id); bare ids are legacy YouTube ids."""
    s = str(song_id or "").strip()
    if is_seed_id(s):
        return "seed", s
    head, sep, rest = s.partition(":")
    if sep and head in SOURCES and rest:
        return head, rest
    return "youtube", s


def canonical_id(song_id: str = "", source: str = "", native_id: str = "") -> str:
    """Canonical ``<source>:<id>`` from any of the shapes callers send.

    Accepts a full canonical id, a bare YouTube id, or source+native.
    Seed ids pass through unchanged (they are not playable tracks).
    """
    if native_id:
        src = (source or "youtube").strip().lower()
        return f"{src}:{native_id}"
    s = str(song_id or "").strip()
    if not s:
        return ""
    if is_seed_id(s):
        return s
    head, sep, rest = s.partition(":")
    if sep and head in SOURCES and rest:
        return s
    if source:
        return f"{source.strip().lower()}:{s}"
    # Bare id: legacy ML rows are YouTube video ids.
    return f"youtube:{s}"


def canonical_track_id(track: dict) -> str:
    """Canonical id for a backend Track dict {id, source, url}."""
    tid = str(track.get("id") or track.get("track_id") or track.get("song_id") or "")
    src = str(track.get("source") or "")
    # Backend ids may already be source-scoped with a short prefix
    # (yt:<id>); normalise the known aliases.
    alias = {"yt": "youtube", "ytmusic": "youtube", "sp": "spotify"}
    head, sep, rest = tid.partition(":")
    if sep and head in alias and rest:
        return f"{alias[head]}:{rest}"
    return canonical_id(tid, source=src)


def is_playable_id(song_id: str) -> bool:
    s = str(song_id or "")
    if not s or is_seed_id(s):
        return False
    src, native = split_canonical(s)
    return src in SOURCES and bool(native)

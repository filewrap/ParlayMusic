"""Prepare short clips exclusively from an operator-authorized local PCM WAV library.

No network, cookies, streaming keys or external decoders. Matching a title or
YouTube identifier is only a lookup into the manifest; it grants no rights.
"""
import hashlib
import json
import os
from pathlib import Path
import stat
import tempfile
import wave


def _fold(s):
    return " ".join(str(s or "").casefold().split())


def _entry(track_id, title, artist):
    base = os.environ.get("PARLAY_ML_AUTHORIZED_AUDIO_DIR", "").strip()
    if not base or not Path(base).is_absolute():
        return None
    root = Path(base).resolve()
    manifest = root / "manifest.json"
    if manifest.is_symlink() or not manifest.is_file() or manifest.stat().st_size > (4 << 20):
        return None
    records = json.loads(manifest.read_text(encoding="utf-8"))
    if not isinstance(records, list):
        return None
    rows = [r for r in records if isinstance(r, dict) and r.get("authorized_for_ml") is True]
    # An exact catalog identifier must not fall through to an unrelated title.
    if track_id:
        matches = [r for r in rows if str(r.get("id", "")) == str(track_id)]
    else:
        matches = [r for r in rows if title and _fold(r.get("title")) == _fold(title)
                   and (not artist or _fold(r.get("artist")) == _fold(artist))]
    if len(matches) != 1:
        return None
    row = matches[0]
    name = row.get("file")
    if not isinstance(name, str) or name != os.path.basename(name) or not name.lower().endswith(".wav"):
        return None
    return row, root / name


def fetch_any(video_id=None, title="", artist="", workdir=None, *, track_id=None):
    """Return (working copy, provenance) or (None, {}); never remove caller files."""
    created = None
    try:
        entry = _entry(track_id or ("youtube:" + str(video_id) if video_id else None), title, artist)
        if entry is None:
            return None, {}
        row, src = entry
        fd = os.open(src, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, "rb") as f:
            if not stat.S_ISREG(os.fstat(f.fileno()).st_mode):
                return None, {}
            with wave.open(f, "rb") as reader:
                rate, channels, width = reader.getframerate(), reader.getnchannels(), reader.getsampwidth()
                if not (8000 <= rate <= 96000 and channels in (1, 2) and width == 2 and reader.getcomptype() == "NONE"):
                    return None, {}
                frames = reader.readframes(min(reader.getnframes(), 90 * rate))
                if not frames or len(frames) % (channels * width):
                    return None, {}
        with tempfile.NamedTemporaryFile(dir=workdir, prefix="parlay-licensed-", suffix=".wav", delete=False) as tmp:
            created = tmp.name
            with wave.open(tmp, "wb") as out:
                out.setparams((channels, width, rate, 0, "NONE", "not compressed"))
                out.writeframes(frames)
        return created, {"source": "authorized-local-wav", "clip_secs": len(frames) / (channels * width * rate),
                         "resolved_title": row.get("title") or title, "resolved_artist": row.get("artist") or artist,
                         "catalog_id": row.get("id"), "audio_sha256": hashlib.sha256(frames).hexdigest()}
    except (TypeError, ValueError, OSError, EOFError, wave.Error):
        if created:
            cleanup_wav(created)
        return None, {}


def fetch_clip(video_id, workdir=None):
    """Legacy lookup. The supplied id must be mapped to independently licensed input."""
    return fetch_any(video_id, workdir=workdir)[0]


def cleanup_wav(wav_path):
    # Only remove a single temp copy made here; never a workdir or source tree.
    if wav_path and Path(wav_path).name.startswith("parlay-licensed-") and str(wav_path).endswith(".wav"):
        try:
            os.unlink(wav_path)
        except FileNotFoundError:
            pass

#!/usr/bin/env python3
"""JSON-lines media worker for the supported non-YouTube providers.

YouTube belongs in the official visible player, never in a server-side
downloader. No credential files are discovered, mounted or read here.
"""
import json
import os
import re
import sys
from urllib.parse import urlsplit


class PolicyError(ValueError):
    pass


def _provider(raw):
    """Only the providers actually routed here by the Go backend.

    Specifying the extractor as well as the entry URL prevents playlists or
    transparent extractor redirects from switching to a different provider.
    """
    if not isinstance(raw, str):
        raise PolicyError("Unsupported media source")
    if re.fullmatch(r"scsearch\d{0,2}:.+", raw):
        return "soundcloud"
    u = urlsplit(raw)
    host = (u.hostname or "").lower().rstrip(".")
    if u.scheme not in ("http", "https") or u.username is not None or u.password is not None:
        raise PolicyError("Use a supported provider link; open YouTube in its official player.")
    for domain, provider in (("soundcloud.com", "soundcloud"), ("tiktok.com", "tiktok")):
        if host == domain or host.endswith("." + domain):
            return provider
    raise PolicyError("Use a supported provider link; open YouTube in its official player.")


def _base_opts(provider):
    # Match the extractor namespace and deny the generic and every other
    # extractor. Do not load config/plugins, impersonate clients or retry refusals.
    return {"quiet": True, "no_warnings": True, "noprogress": True, "noplaylist": True,
            "socket_timeout": 15, "retries": 0, "fragment_retries": 0, "extractor_retries": 0,
            "allowed_extractors": [provider + r"(?::.*)?$"],
            "logger": _PrivateLogger()}


class _PrivateLogger:
    def debug(self, *_): pass
    def info(self, *_): pass
    def warning(self, *_): pass
    def error(self, *_): pass


def _run(method, params):
    if method == "ping":
        return {"ok": True}
    if method == "version":
        import yt_dlp.version
        return {"version": yt_dlp.version.__version__}
    if method == "download_video" or "po_token" in params:
        raise PolicyError("YouTube is available in the official player, not as a download.")
    if method not in ("extract", "download"):
        raise ValueError("unknown media worker method")
    url = params.get("url", "")
    provider = _provider(url)
    opts = _base_opts(provider)
    outdir = params.get("dir", "")
    if method == "download":
        if not outdir:
            raise ValueError("download directory is required")
        os.makedirs(outdir, exist_ok=True)
        opts.update({"format": "bestaudio/best", "restrictfilenames": True,
                     "outtmpl": os.path.join(outdir, "%(id).96B.%(ext)s"),
                     "postprocessors": [{"key": "FFmpegExtractAudio", "preferredcodec": "mp3",
                                          "preferredquality": "0"}]})
    import yt_dlp
    with yt_dlp.YoutubeDL(opts) as ydl:
        result = ydl.extract_info(url, download=(method == "download"))
        if not result:
            raise ValueError("provider returned no media")
        if method == "extract":
            return ydl.sanitize_info(result)
        # Determine the exact postprocessed path for this request. Never scan
        # the directory for the newest file: another job may own that file.
        path = os.path.splitext(ydl.prepare_filename(result))[0] + ".mp3"
        if not os.path.isfile(path) or os.stat(path).st_size == 0:
            raise ValueError("no file was produced")
        return {"file_path": path}


def main():
    for line in sys.stdin:
        rid = None
        try:
            req = json.loads(line)
            rid = req.get("id")
            result = _run(req.get("method"), req.get("params") or {})
            response = {"id": rid, "result": result}
        except PolicyError as exc:
            response = {"id": rid, "error": {"code": "unsupported_source", "message": str(exc)}}
        except Exception:
            # Provider exceptions can contain signed URLs or credentials.
            response = {"id": rid, "error": {"code": "failed", "message": "Media worker could not complete this request."}}
        print(json.dumps(response), flush=True)


if __name__ == "__main__":
    main()

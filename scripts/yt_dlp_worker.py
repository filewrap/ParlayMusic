#!/usr/bin/env python3
"""Persistent yt-dlp worker daemon for the Parlay Go backend.

ONE process started once at Go boot, persistent stdin/stdout
JSON-RPC lines, warm yt_dlp.YoutubeDL in RAM, zero per-call forks
(FINAL-ARCHITECTURE.md §1.3 Part 2, §8.1). This is the ONLY yt-dlp
path in the new architecture: the fallback when native InnerTube
hits an age-gated or signature-ciphered edge case, the TikTok
metadata path, and the YouTube/Spotify download path.

Cookie policy (probe 2026-11-05): COOKIELESS FIRST. Passing cookies
switches yt-dlp's default client set to the logged-in set
(web_embedded/tv_samsung/web, web_creator for premium), whose
web/web_creator formats need GVS PO tokens — without a PO provider
those formats are skipped or 403 (the VPS probe got a URL with
cookies that 403'd on fetch). So the warm instance never carries a
cookie file; cookies are used ONLY as a one-shot retry when the
cookieless attempt fails with an age-gate / login error
(_needs_auth), for genuinely age-restricted or members-only videos.

Protocol: one JSON object per line, both directions.
  Request:  {"id": <int>, "method": <str>, "params": {...}}
  Response: {"id": <int>, "result": {...}}
  Error:    {"id": <int>, "error": {"code": <str>, "message": <str>}}

Methods:
  ping     -> {"ok": true} (no network)
  version  -> {"version": "<yt-dlp version>"}
  extract  -> {"url": ..., "po_token": ...} -> yt-dlp -J metadata (download=False)
  download -> {"url": ..., "dir": ..., "po_token": ...} -> bestaudio, extracted to mp3,
              {"file_path": ...}

po_token (optional, both methods) is a yt-dlp PO token in --po-token
form, "android_vr.player+<token>", minted by the bgutil POT sidecar and
handed over by the Go backend (internal/pot). It is passed to
yt-dlp as the Python-API equivalent of
--extractor-args "youtube:po_token=android_vr.player+<token>":
{"extractor_args": {"youtube": {"po_token": ["android_vr.player+<token>"]}}}
— the shape YoutubeIE._get_config_po_token reads via
_configuration_arg('po_token', ..., ie_key=YoutubeIE) in
yt_dlp/extractor/youtube/_video.py. The token is attached ONLY to
the cookieless attempt: an anonymously minted token mixed with
authenticated session cookies can fail validation server-side, so
the cookie retry (genuinely age-gated / members-only videos) runs
tokenless, exactly as before.

Stdout carries ONLY JSON-RPC lines: both YoutubeDL instances run
with "noprogress": True, because yt-dlp's [download] progress bar
is written to stdout with "\\r" separators and would otherwise be
glued onto the same physical line as the JSON response, breaking
the Go client's framing (proven 2026-11-03: the download response
was lost and the caller hung until its timeout).

Run with the yt-dlp venv python (system python3 does NOT have
yt_dlp): scripts/yt-dlp-venv/bin/python scripts/yt_dlp_worker.py
The Go client locates that python itself; this script only requires
that `import yt_dlp` works in whatever interpreter runs it.
"""

import glob
import json
import os
import random
import sys

try:
    import yt_dlp
except ImportError as exc:  # pragma: no cover - startup failure
    sys.stderr.write("yt_dlp_worker: yt_dlp is not importable: %s\n" % exc)
    sys.stderr.write("yt_dlp_worker: run with scripts/yt-dlp-venv/bin/python\n")
    raise SystemExit(1)

_YDL = None
_YDL_COOKIES = None
_YDL_COOKIES_FILE = None


_COOKIE_ENV_KEYS = ("YTDLP_COOKIEFILE", "YTDLP_COOKIES",
                    "YOUTUBE_COOKIEFILE", "YOUTUBE_COOKIES", "COOKIE_FILE")
_COOKIE_DIR_ENV_KEYS = ("YTDLP_COOKIE_DIR", "YTDLP_COOKIES_DIR",
                        "YOUTUBE_COOKIE_DIR", "COOKIE_DIR")


def _cookie_pool_in(directory):
    """Non-empty *.txt cookie files in a directory, sorted.

    example.txt is skipped (YukkiMusic cookies loader rule).
    """
    out = []
    for path in sorted(glob.glob(os.path.join(directory, "*.txt"))):
        if os.path.basename(path) == "example.txt":
            continue
        try:
            if os.path.isfile(path) and os.path.getsize(path) > 0:
                out.append(os.path.abspath(path))
        except OSError:
            continue
    return out


def _find_cookie_files():
    """Locate the YouTube/yt-dlp cookie pool (rotation, item 28).

    YukkiMusic keeps config/cookies/*.txt and picks a random file
    per yt-dlp call (cookies.GetRandomCookieFile). Parlay shape:
    an explicit cookie DIRECTORY env (YTDLP_COOKIE_DIR etc.) is
    the pool; an explicit cookie FILE env is the pool head plus
    any sibling *.txt files next to it, so dropping cookies2.txt
    beside the configured cookies.txt (the compose ./cookies
    mount) enables rotation with no config change; otherwise
    the known locations are checked as directories first
    (/cookies, <repo>/cookies), then as single files.
    """
    for env_k in _COOKIE_DIR_ENV_KEYS:
        val = os.environ.get(env_k)
        if val and os.path.isdir(val):
            pool = _cookie_pool_in(val)
            if pool:
                return pool
    for env_k in _COOKIE_ENV_KEYS:
        val = os.environ.get(env_k)
        if not val:
            continue
        if os.path.isdir(val):
            pool = _cookie_pool_in(val)
            if pool:
                return pool
        elif os.path.isfile(val):
            head = os.path.abspath(val)
            pool = [head]
            for path in _cookie_pool_in(os.path.dirname(head)):
                if path != head:
                    pool.append(path)
            return pool
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    for directory in ("/cookies", os.path.join(root, "cookies"),
                      os.path.join(root, "data", "cookies")):
        if os.path.isdir(directory):
            pool = _cookie_pool_in(directory)
            if pool:
                return pool
    candidates = [
        "/root/cookies.txt",
        os.path.expanduser("~/cookies.txt"),
        os.path.join(root, "data", "cookies.txt"),
        os.path.join(root, "cookies.txt"),
    ]
    for c in candidates:
        if os.path.isfile(c):
            return [os.path.abspath(c)]
    return []


def _find_cookie_file():
    """First cookie file of the pool, or None (compat helper)."""
    pool = _find_cookie_files()
    return pool[0] if pool else None


def _rotated_cookie_files():
    """Pool in rotation order: random head, then the rest.

    The random pick is YukkiMusic's GetRandomCookieFile; the
    remaining files follow in pool order so a dead/expired
    cookie file fails over to the next one instead of failing
    the whole auth retry.
    """
    pool = _find_cookie_files()
    if len(pool) <= 1:
        return pool
    head = random.choice(pool)
    return [head] + [p for p in pool if p != head]


def _base_opts():
    """Opts shared by every YoutubeDL instance built here."""
    return {
        "quiet": True,
        "no_warnings": True,
        "noprogress": True,
        "noplaylist": True,
        "socket_timeout": 30,
        "retries": 3,
        "remote_components": ["ejs:github"],
        # No forced player_client (step 9 E2E, 2026-12-09, VPS):
        # forcing mweb returned storyboard-only formats token or
        # not ("Requested format is not available"); forcing
        # android_vr extracts format 251 with the token but its
        # stream URL 403s past ~1 MiB on download. yt-dlp's
        # default cookieless client set (visionos HLS at the
        # pinned version) downloads the full file. Extract with a
        # token still pins android_vr (see _ydl_for_po_token) so
        # the android_vr.player+ token is actually presented.
        "extractor_args": {"youtube": {}},
    }


def _ydl_for_po_token(po_token):
    """A fresh YoutubeDL instance carrying one PO token.

    Built per call, not warm: the warm instance is shared and its
    opts are fixed at construction, while a token is bound to one
    video id. The token is the --po-token CLI value
    ("android_vr.player+<token>"); YoutubeIE._get_config_po_token reads it
    from extractor_args.youtube.po_token (a list) and presents it on
    the android_vr client's player request (player_client pinned
    to ["android_vr"] here, matching the token prefix; downloads
    deliberately do NOT pin a client — see _base_opts). The token
    VALUE is never logged.
    """
    opts = _base_opts()
    opts["extractor_args"]["youtube"]["player_client"] = ["android_vr"]
    opts["extractor_args"]["youtube"]["po_token"] = [po_token]
    sys.stderr.write("yt-dlp: extract with po_token (client android_vr, context player)\n")
    sys.stderr.flush()
    return yt_dlp.YoutubeDL(opts)


def _ydl():
    """One warm YoutubeDL instance for the life of the process.

    COOKIELESS by design (see module docstring): the default client
    set stays the cookieless one, so no PO-gated formats are pulled
    in. Cookies are only used by _ydl_cookies() as a retry.
    """
    global _YDL
    if _YDL is None:
        _YDL = yt_dlp.YoutubeDL(_base_opts())
    return _YDL


# Substrings (lowercased) in a yt-dlp error that mean "this video
# needs a logged-in session" — age gates, login gates, members-only.
# Anything else (bot-check 403, PO-token 403, unavailable, network)
# is NOT retried with cookies: cookies cannot fix those, and the VPS
# probe proved a cookie retry can hand back a URL that 403s on fetch.
_AUTH_MARKERS = (
    "age-restricted",
    "age restricted",
    "age-verification",
    "age verification",
    "sign in to confirm",
    "login required",
    "log in to",
    "login to",
    "members-only",
    "members only",
    "private video",
    "only available to",
    "premium members",
)


def _needs_auth(msg):
    """True when a yt-dlp failure looks like an age/login gate."""
    m = (msg or "").lower()
    return any(marker in m for marker in _AUTH_MARKERS)


def _ydl_cookies(cookie_file=None):
    """YoutubeDL instance WITH one cookie file, or None.

    With no argument the rotation head is used and the instance
    is cached per file (a different rotated file rebuilds it).
    Returns None when no cookie file exists, so the caller can
    report honestly instead of retrying into the void.
    """
    global _YDL_COOKIES, _YDL_COOKIES_FILE
    cf = cookie_file
    if cf is None:
        pool = _rotated_cookie_files()
        if not pool:
            return None
        cf = pool[0]
    if _YDL_COOKIES is None or _YDL_COOKIES_FILE != cf:
        opts = _base_opts()
        opts["cookiefile"] = cf
        # Resolve audio-only media. The default yt-dlp selection can
        # return an audio+video aggregate whose URL is not a valid input
        # for the audio DSP, or fail format selection after the
        # client has exposed only adaptive formats.
        opts["format"] = "251/bestaudio/best"
        _YDL_COOKIES = yt_dlp.YoutubeDL(opts)
        _YDL_COOKIES_FILE = cf
    return _YDL_COOKIES


def _extract(params):
    url = (params or {}).get("url", "")
    if not url:
        raise ValueError("extract: url is required")
    po_token = (params or {}).get("po_token", "")
    # The token rides only on the cookieless attempt (see module
    # docstring): the cookie retry below runs tokenless.
    ydl = _ydl_for_po_token(po_token) if po_token else _ydl()
    try:
        return ydl.extract_info(url, download=False)
    except Exception as exc:  # noqa: BLE001 - retry path below
        if po_token:
            # PO-token android_vr can bot-check while the default
            # cookieless client set (visionos etc.) still passes;
            # try it tokenless before cookies/failure.
            try:
                return _ydl().extract_info(url, download=False)
            except Exception:
                pass
        if not _needs_auth(str(exc)):
            raise
        pool = _rotated_cookie_files()
        if not pool:
            raise
        sys.stderr.write(
            "yt-dlp: cookieless extract failed (%s), retrying with "
            "cookies (%d file(s) in rotation)\n"
            % (str(exc)[:160], len(pool)))
        sys.stderr.flush()
        last = None
        for cf in pool:
            try:
                return _ydl_cookies(cf).extract_info(url, download=False)
            except Exception as exc2:  # noqa: BLE001 - try next cookie file
                last = exc2
                sys.stderr.write(
                    "yt-dlp: cookie file %s failed (%s), rotating\n"
                    % (os.path.basename(cf), str(exc2)[:160]))
                sys.stderr.flush()
        raise RuntimeError(
            "extract failed cookieless (%s) and with cookies (%s)"
            % (exc, last))


def _download(params):
    url = (params or {}).get("url", "")
    outdir = (params or {}).get("dir", "")
    if not url:
        raise ValueError("download: url is required")
    if not outdir:
        raise ValueError("download: dir is required")
    po_token = (params or {}).get("po_token", "")
    os.makedirs(outdir, exist_ok=True)
    outtmpl = os.path.join(outdir, "%(title).150B [%(id)s].%(ext)s")
    opts = _base_opts()
    opts.update({
        "format": "251/bestaudio/best",
        "outtmpl": outtmpl,
        "restrictfilenames": True,
        # NOTE: the mp3 extraction is NOT wired by "extractaudio" /
        # "audioformat" params — those keys are only read by the yt-dlp
        # CLI entrypoint (yt_dlp/__init__.py), which translates
        # --extract-audio into a postprocessors list. The Python API
        # needs the postprocessor entry explicitly (proven 2026-11-03:
        # without it the daemon downloaded a raw .webm and skipped the
        # ffmpeg mp3 step entirely, even with the extract keys set).
        "postprocessors": [{
            "key": "FFmpegExtractAudio",
            "preferredcodec": "mp3",
            "preferredquality": "0",
        }],
    })
    # The token rides only on the cookieless attempt (see module
    # docstring); the cookie retry below drops it again.
    if po_token:
        opts["extractor_args"]["youtube"]["po_token"] = [po_token]
        sys.stderr.write("yt-dlp: download with po_token (default clients, android_vr.player+ token)\n")
        sys.stderr.flush()
    # Cookieless first (see module docstring); retry with cookies
    # only on an age/login gate.
    before = set(os.listdir(outdir))
    try:
        yt_dlp.YoutubeDL(opts).download([url])
    except Exception as exc:  # noqa: BLE001 - retry path below
        if not _needs_auth(str(exc)):
            raise
        pool = _rotated_cookie_files()
        if not pool:
            raise
        sys.stderr.write(
            "yt-dlp: cookieless download failed (%s), retrying with "
            "cookies (%d file(s) in rotation)\n"
            % (str(exc)[:160], len(pool)))
        sys.stderr.flush()
        # Anonymously minted token + authenticated cookies can fail
        # validation server-side: the cookie retry runs tokenless.
        opts.pop("extractor_args", None)
        last = None
        for cf in pool:
            opts["cookiefile"] = cf
            try:
                yt_dlp.YoutubeDL(opts).download([url])
                last = None
                break
            except Exception as exc2:  # noqa: BLE001 - try next cookie file
                last = exc2
                sys.stderr.write(
                    "yt-dlp: cookie file %s failed (%s), rotating\n"
                    % (os.path.basename(cf), str(exc2)[:160]))
                sys.stderr.flush()
        if last is not None:
            raise RuntimeError(
                "download failed cookieless (%s) and with cookies (%s)"
                % (exc, last))
    after = sorted(
        (os.path.join(outdir, f) for f in os.listdir(outdir)
         if f not in before and os.path.isfile(os.path.join(outdir, f))),
        key=os.path.getmtime,
    )
    if not after:
        raise RuntimeError("yt-dlp download produced no file for %s" % url)
    return {"file_path": after[-1]}


# 720p video format ladder (TODO1 group C; TgMusicBot
# downloader/youtube.go + Parvati iota.rs shape): prefer mp4
# video + m4a audio for a clean merge, never above max_height.
def _video_format(max_height):
    return (
        "bestvideo[height<=%d][ext=mp4]+bestaudio[ext=m4a]/"
        "best[height<=%d][ext=mp4]/"
        "bestvideo[height<=%d]+bestaudio/"
        "best[height<=%d]"
    ) % (max_height, max_height, max_height, max_height)


def _download_video(params):
    """Download ONE exact video at <= max_height (default 720).

    Returns file_path/id/title/duration/width/height/vcodec/
    acodec proving a real video stream landed. A result with no
    video codec or above the height cap is deleted and raised —
    the caller must never fall back to audio silently.
    """
    url = (params or {}).get("url", "")
    outdir = (params or {}).get("dir", "")
    if not url:
        raise ValueError("download_video: url is required")
    if not outdir:
        raise ValueError("download_video: dir is required")
    max_height = int((params or {}).get("max_height") or 720)
    po_token = (params or {}).get("po_token", "")
    os.makedirs(outdir, exist_ok=True)
    opts = _base_opts()
    opts.update({
        "format": _video_format(max_height),
        "merge_output_format": "mp4",
        "outtmpl": os.path.join(outdir, "%(title).150B [%(id)s].%(ext)s"),
        "restrictfilenames": True,
    })
    if po_token:
        opts["extractor_args"]["youtube"]["po_token"] = [po_token]

    def attempt(o):
        return yt_dlp.YoutubeDL(o).extract_info(url, download=True)

    try:
        info = attempt(opts)
    except Exception as exc:  # noqa: BLE001 - retry path below
        if not _needs_auth(str(exc)):
            raise
        pool = _rotated_cookie_files()
        if not pool:
            raise
        opts.pop("extractor_args", None)
        last = None
        info = None
        for cf in pool:
            opts["cookiefile"] = cf
            try:
                info = attempt(opts)
                last = None
                break
            except Exception as exc2:  # noqa: BLE001 - next cookie file
                last = exc2
        if info is None:
            raise RuntimeError(
                "download_video failed cookieless (%s) and with cookies (%s)"
                % (exc, last))
    downloads = (info or {}).get("requested_downloads") or []
    chosen = downloads[0] if downloads else (info or {})
    file_path = chosen.get("filepath") or ""
    height = chosen.get("height") or (info or {}).get("height") or 0
    width = chosen.get("width") or (info or {}).get("width") or 0
    vcodec = chosen.get("vcodec") or (info or {}).get("vcodec") or ""
    acodec = chosen.get("acodec") or (info or {}).get("acodec") or ""
    if not file_path or not os.path.isfile(file_path):
        raise RuntimeError("yt-dlp download_video produced no file for %s" % url)
    if not vcodec or vcodec == "none" or not height:
        os.unlink(file_path)
        raise RuntimeError(
            "download_video for %s produced no video stream (vcodec=%r)"
            % (url, vcodec))
    if height > max_height:
        os.unlink(file_path)
        raise RuntimeError(
            "download_video for %s exceeded %dp cap (got %dp)"
            % (url, max_height, height))
    return {
        "file_path": file_path,
        "id": (info or {}).get("id", ""),
        "title": (info or {}).get("title", ""),
        "duration": (info or {}).get("duration") or 0,
        "width": width,
        "height": height,
        "vcodec": vcodec,
        "acodec": acodec,
    }


_METHODS = {
    "ping": lambda params: {"ok": True},
    "version": lambda params: {"version": yt_dlp.version.__version__},
    "extract": _extract,
    "download": _download,
    "download_video": _download_video,
}


def main():
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            req = json.loads(line)
        except ValueError as exc:
            sys.stdout.write(json.dumps(
                {"id": None, "error": {"code": "bad_request",
                                       "message": "unparsable JSON: %s" % exc}}) + "\n")
            sys.stdout.flush()
            continue
        rid = req.get("id")
        method = req.get("method")
        params = req.get("params") or {}
        try:
            fn = _METHODS.get(method)
            if fn is None:
                raise ValueError("unknown method: %r" % (method,))
            result = fn(params)
            sys.stdout.write(json.dumps({"id": rid, "result": result}) + "\n")
        except Exception as exc:  # noqa: BLE001 - daemon must never die on a bad call
            sys.stdout.write(json.dumps(
                {"id": rid, "error": {"code": "failed",
                                      "message": str(exc)}}) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()

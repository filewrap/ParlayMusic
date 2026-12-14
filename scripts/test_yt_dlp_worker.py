"""Tests for the yt-dlp worker's cookieless-first cookie policy.

Probe 2026-11-05: passing cookies switches yt-dlp's default client
set to the logged-in set (web_embedded/tv_samsung/web, web_creator
for premium), whose web/web_creator formats need GVS PO tokens — the
VPS probe got a URL with cookies that 403'd on fetch. So the daemon
is cookieless first and retries with cookies ONLY on age/login gates.

Run with the yt-dlp venv python (system python3 does NOT have
yt_dlp): scripts/yt-dlp-venv/bin/python scripts/test_yt_dlp_worker.py
(no pytest dependency — a minimal runner at the bottom runs each
test_* function).
"""

import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import yt_dlp_worker as w


def test_needs_auth_age_gate():
    assert w._needs_auth("ERROR: Age-restricted video")
    assert w._needs_auth("Sign in to confirm your age")
    assert w._needs_auth("This video is only available to Music Premium members")
    assert w._needs_auth("Private video. Sign in if you've been granted access.")
    assert w._needs_auth("Login required to access this video")


def test_needs_auth_bot_check():
    # "Sign in to confirm you're not a bot" is an IP/bot check, not
    # an age gate — but it contains the same "sign in to confirm"
    # phrase, so it retries with cookies (a logged-in session is the
    # only thing that could help there).
    assert w._needs_auth("Sign in to confirm you're not a bot")


def test_needs_auth_not_auth():
    assert not w._needs_auth("ERROR: unable to download video data: HTTP Error 403: Forbidden")
    assert not w._needs_auth("android_vr client https formats require a GVS PO Token which was not provided")
    assert not w._needs_auth("Video unavailable")
    assert not w._needs_auth("Unable to extract video data")
    assert not w._needs_auth("")
    assert not w._needs_auth(None)


def test_warm_instance_is_cookieless_even_with_cookie_file():
    """The warm _ydl() instance must never carry a cookie file, even
    when one exists on disk — that is the whole policy."""
    import tempfile

    with tempfile.TemporaryDirectory() as td:
        cookie = os.path.join(td, "cookies.txt")
        with open(cookie, "w") as f:
            f.write("# Netscape HTTP Cookie File\n")
        old = os.environ.get("YTDLP_COOKIEFILE")
        os.environ["YTDLP_COOKIEFILE"] = cookie
        try:
            w._YDL = None
            w._YDL_COOKIES = None
            ydl = w._ydl()
            assert "cookiefile" not in ydl.params, "warm instance carries a cookie file"
            # The cookies instance DOES carry it (and only it).
            ydl_c = w._ydl_cookies()
            assert ydl_c is not None
            assert ydl_c.params.get("cookiefile") == cookie
        finally:
            if old is None:
                os.environ.pop("YTDLP_COOKIEFILE", None)
            else:
                os.environ["YTDLP_COOKIEFILE"] = old
            w._YDL = None
            w._YDL_COOKIES = None


def test_cookies_instance_is_none_without_cookie_file():
    import tempfile

    saved = {}
    for k in ("YTDLP_COOKIEFILE", "YTDLP_COOKIES", "YOUTUBE_COOKIEFILE",
              "YOUTUBE_COOKIES", "COOKIE_FILE", "YTDLP_COOKIE_DIR",
              "YTDLP_COOKIES_DIR", "YOUTUBE_COOKIE_DIR", "COOKIE_DIR"):
        saved[k] = os.environ.pop(k, None)
    old_home = os.environ.get("HOME")
    try:
        with tempfile.TemporaryDirectory() as td:
            # Point $HOME at the empty tmp dir so ~/cookies.txt is
            # not found, and the repo data/cookies.txt is not under it.
            os.environ["HOME"] = td
            w._YDL_COOKIES = None
            assert w._ydl_cookies() is None
    finally:
        for k, v in saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        if old_home is None:
            os.environ.pop("HOME", None)
        else:
            os.environ["HOME"] = old_home
        w._YDL_COOKIES = None



def _clear_cookie_env():
    saved = {}
    for k in w._COOKIE_ENV_KEYS + w._COOKIE_DIR_ENV_KEYS:
        saved[k] = os.environ.pop(k, None)
    return saved


def _restore_env(saved):
    for k, v in saved.items():
        if v is None:
            os.environ.pop(k, None)
        else:
            os.environ[k] = v


def test_cookie_pool_from_directory():
    """Rotation pool (item 28): a cookie directory yields every
    non-empty *.txt except example.txt, sorted."""
    import tempfile

    saved = _clear_cookie_env()
    try:
        with tempfile.TemporaryDirectory() as td:
            for name, body in (("b.txt", "x"), ("a.txt", "x"),
                               ("example.txt", "x"), ("empty.txt", ""),
                               ("notes.md", "x")):
                with open(os.path.join(td, name), "w") as f:
                    f.write(body)
            os.environ["YTDLP_COOKIE_DIR"] = td
            pool = w._find_cookie_files()
            assert [os.path.basename(p) for p in pool] == ["a.txt", "b.txt"], pool
            # Rotation order is a permutation of the pool.
            for _ in range(20):
                assert sorted(w._rotated_cookie_files()) == pool
    finally:
        _restore_env(saved)


def test_cookie_pool_siblings_of_explicit_file():
    """An explicit cookies.txt pulls in sibling *.txt files so the
    compose ./cookies mount rotates with no config change; the
    explicit file stays pool head."""
    import tempfile

    saved = _clear_cookie_env()
    try:
        with tempfile.TemporaryDirectory() as td:
            main = os.path.join(td, "cookies.txt")
            for name in ("cookies.txt", "cookies2.txt"):
                with open(os.path.join(td, name), "w") as f:
                    f.write("x")
            os.environ["YTDLP_COOKIEFILE"] = main
            pool = w._find_cookie_files()
            assert pool[0] == os.path.abspath(main), pool
            assert len(pool) == 2, pool
            assert w._find_cookie_file() == os.path.abspath(main)
    finally:
        _restore_env(saved)

def test_video_format_caps_height():
    fmt = w._video_format(720)
    assert "bestvideo[height<=720][ext=mp4]+bestaudio[ext=m4a]" in fmt
    assert "1080" not in fmt


def test_download_video_validates_stream():
    import tempfile

    class FakeYDL:
        info = None

        def __init__(self, opts):
            self.opts = opts

        def extract_info(self, url, download=True):
            assert download
            return FakeYDL.info

    old = w.yt_dlp.YoutubeDL
    w.yt_dlp.YoutubeDL = FakeYDL
    try:
        with tempfile.TemporaryDirectory() as td:
            path = os.path.join(td, "v.mp4")
            with open(path, "wb") as f:
                f.write(b"x")
            FakeYDL.info = {
                "id": "dQw4w9WgXcQ", "title": "T", "duration": 10,
                "requested_downloads": [{
                    "filepath": path, "height": 720, "width": 1280,
                    "vcodec": "avc1", "acodec": "mp4a",
                }],
            }
            out = w._download_video({
                "url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
                "dir": td, "max_height": 720,
            })
            assert out["height"] == 720 and out["vcodec"] == "avc1"
            # Above cap: refused and file deleted.
            FakeYDL.info["requested_downloads"][0]["height"] = 1080
            try:
                w._download_video({"url": "u", "dir": td, "max_height": 720})
                raise AssertionError("1080p accepted")
            except RuntimeError:
                pass
            assert not os.path.exists(path)
            # No video codec: refused.
            with open(path, "wb") as f:
                f.write(b"x")
            FakeYDL.info["requested_downloads"][0].update(
                {"height": 720, "vcodec": "none"})
            try:
                w._download_video({"url": "u", "dir": td, "max_height": 720})
                raise AssertionError("audio-only accepted")
            except RuntimeError:
                pass
    finally:
        w.yt_dlp.YoutubeDL = old

if __name__ == "__main__":
    # Minimal runner (no pytest dependency): run each test_* function.
    import traceback

    failures = 0
    for name, fn in sorted(list(globals().items())):
        if not name.startswith("test_"):
            continue
        try:
            fn()
            print(f"PASS {name}")
        except Exception:
            failures += 1
            print(f"FAIL {name}")
            traceback.print_exc()
    sys.exit(1 if failures else 0)

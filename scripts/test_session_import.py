"""Tests for session_import.py any-format parsing/conversion.

Run: python3 scripts/test_session_import.py (stdlib only,
minimal runner like test_yt_dlp_worker.py).
"""

import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import session_import as si

KEY = bytes(range(256))


def _sess(fmt="telethon"):
    return si.Session(fmt, 2, KEY, address="149.154.167.51", port=443,
                      api_id=12345, user_id=987654321, is_bot=False)


def test_telethon_roundtrip():
    s = si.encode_telethon(_sess())
    back = si.parse_any(s)
    assert back.format == "telethon", back.format
    assert back.dc_id == 2 and back.auth_key == KEY
    assert back.address == "149.154.167.51" and back.port == 443


def test_gramjs_roundtrip():
    s = si.encode_gramjs(_sess())
    back = si.parse_any(s)
    assert back.format == "gramjs", back.format
    assert back.dc_id == 2 and back.auth_key == KEY
    assert back.address == "149.154.167.51" and back.port == 443


def test_pyrogram_roundtrip_and_old_formats():
    import base64
    import struct

    s = si.encode_pyrogram(_sess())
    back = si.parse_any(s)
    assert back.format == "pyrogram", back.format
    assert back.api_id == 12345 and back.user_id == 987654321
    assert back.auth_key == KEY and back.dc_id == 2

    old64 = base64.urlsafe_b64encode(
        struct.pack(">B?256sQ?", 4, False, KEY, 555, True)).decode()
    back = si.parse_any(old64)
    assert back.format == "pyrogram" and back.dc_id == 4
    assert back.user_id == 555 and back.is_bot is True

    old32 = base64.urlsafe_b64encode(
        struct.pack(">B?256sI?", 1, False, KEY, 777, False)).decode()
    back = si.parse_any(old32)
    assert back.format == "pyrogram" and back.dc_id == 1
    assert back.user_id == 777


def test_cross_format_conversion_preserves_key_and_dc():
    tele = si.encode_telethon(_sess())
    sess = si.parse_any(tele)
    pyro = si.encode_pyrogram(sess, api_id=999, user_id=111)
    back = si.parse_any(pyro)
    assert back.auth_key == KEY and back.dc_id == 2
    assert back.api_id == 999 and back.user_id == 111
    # Pyrogram carries no address: converting back fills the
    # production DC address.
    tele2 = si.encode_telethon(back)
    back2 = si.parse_any(tele2)
    assert back2.address == si.DC_ADDRESSES[2] and back2.port == 443
    gram = si.encode_gramjs(back)
    assert si.parse_any(gram).auth_key == KEY


def test_rejects_garbage_and_empty_key():
    for bad in ("", "hello", "1AAAA", "aGVsbG8="):
        try:
            si.parse_any(bad)
        except ValueError:
            continue
        raise AssertionError("accepted garbage %r" % bad)
    zero = si.Session("telethon", 2, bytes(256),
                      address="149.154.167.51", port=443)
    try:
        si.parse_any(si.encode_telethon(zero))
    except ValueError:
        pass
    else:
        raise AssertionError("accepted all-zero auth key")


def test_describe_never_prints_key():
    text = si.describe(_sess())
    assert KEY.hex() not in text
    assert "sha256:" in text and "TDLib" in text


if __name__ == "__main__":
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

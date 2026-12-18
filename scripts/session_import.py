#!/usr/bin/env python3
"""session_import.py — any-format Telegram session-string import.

Ported mechanism (audit 2026-12-13 item 29): YukkiMusic's
assistant accepts session strings in any library format
(Telethon / Pyrogram / GramJS / mtcute / gotgproto / mtgo /
gogram, auto-converted); TgMusicBot ships Pyrogram+Telethon
parsers (internal/calls/sessions/). This tool is Parlay's
equivalent for the formats with a stable public layout:

  telethon  '1' + urlsafe_b64(>B{4|16}sH256s
              dc_id, ip, port, auth_key)
  pyrogram  urlsafe_b64(>BI?256sQ?   dc_id, api_id, test_mode,
              auth_key, user_id, is_bot)        [current]
            urlsafe_b64(>B?256sQ?  ...)          [old, 64-bit uid]
            urlsafe_b64(>B?256sI?  ...)          [old, 32-bit uid]
  gramjs    '1' + std_b64(dc_id(1) addr_len(2 BE) addr
              port(2 BE) auth_key(256))

It detects the format, reports dc / address / user id and an
auth-key FINGERPRINT (SHA-256 prefix — the key itself is
never printed), and converts between formats, writing the
converted string to a 0600 file (never stdout, never argv:
the input comes from stdin or $PARLAY_SESSION_STRING).

IMPORTANT — TDLib cannot import a string session: Parlay's
assistant is a TDLib session directory and TDLib exposes no
auth-key import API (see scripts/tdlib_login.py). This tool
therefore does NOT pretend to seed the assistant; it is for
inspecting/migrating a session string between MTProto
libraries. For Parlay's assistant, run tdlib_login.py
(phone/code or QR) once on the host.

Usage:
  python3 scripts/session_import.py inspect          < session.txt
  python3 scripts/session_import.py convert --to pyrogram \
      --out converted.txt < session.txt
  PARLAY_SESSION_STRING=... python3 scripts/session_import.py inspect

Convert options: --to telethon|pyrogram|gramjs, --out FILE
(required), --api-id N / --user-id N / --is-bot to fill fields
the source format does not carry (Pyrogram target only).
"""

import argparse
import base64
import hashlib
import ipaddress
import os
import struct
import sys

# Production DC addresses (used when converting a format that
# carries no address, e.g. Pyrogram, to one that needs it).
DC_ADDRESSES = {
    1: "149.154.175.53",
    2: "149.154.167.51",
    3: "149.154.175.100",
    4: "149.154.167.91",
    5: "149.154.171.5",
    203: "149.154.167.40",
}
DEFAULT_PORT = 443


class Session:
    """Canonical session record every format converts through."""

    def __init__(self, fmt, dc_id, auth_key, address=None, port=None,
                 api_id=None, user_id=None, is_bot=False, test_mode=False):
        self.format = fmt
        self.dc_id = dc_id
        self.auth_key = auth_key
        self.address = address
        self.port = port
        self.api_id = api_id
        self.user_id = user_id
        self.is_bot = is_bot
        self.test_mode = test_mode

    def fingerprint(self):
        return hashlib.sha256(self.auth_key).hexdigest()[:16]

    def address_or_default(self):
        if self.address:
            return self.address, self.port or DEFAULT_PORT
        addr = DC_ADDRESSES.get(self.dc_id)
        if not addr:
            raise ValueError(
                "no known production address for dc %d; "
                "source format carries none" % self.dc_id)
        return addr, DEFAULT_PORT


def _b64decode_padded(data, urlsafe):
    data = data.strip()
    data += "=" * (-len(data) % 4)
    if urlsafe:
        return base64.urlsafe_b64decode(data)
    return base64.b64decode(data)


def _valid_dc(dc_id):
    return 1 <= dc_id <= 5 or dc_id == 203


def parse_telethon(s):
    if not s.startswith("1"):
        raise ValueError("telethon: missing version '1'")
    raw = _b64decode_padded(s[1:], urlsafe=True)
    if len(raw) == 263:
        dc_id, ip, port, key = struct.unpack(">B4sH256s", raw)
    elif len(raw) == 275:
        dc_id, ip, port, key = struct.unpack(">B16sH256s", raw)
    else:
        raise ValueError("telethon: bad length %d" % len(raw))
    if not _valid_dc(dc_id) or not any(key):
        raise ValueError("telethon: bad dc_id or empty auth key")
    return Session("telethon", dc_id, key,
                   address=ipaddress.ip_address(ip).compressed, port=port)


def parse_gramjs(s):
    if not s.startswith("1"):
        raise ValueError("gramjs: missing version '1'")
    raw = _b64decode_padded(s[1:], urlsafe=False)
    if len(raw) < 1 + 2 + 2 + 256:
        raise ValueError("gramjs: too short")
    dc_id = raw[0]
    addr_len = struct.unpack(">H", raw[1:3])[0]
    if addr_len > 100 or len(raw) != 1 + 2 + addr_len + 2 + 256:
        raise ValueError("gramjs: bad address length")
    address = raw[3:3 + addr_len].decode("utf-8", "strict")
    if not all(33 <= ord(c) <= 126 for c in address):
        raise ValueError("gramjs: non-printable address")
    port = struct.unpack(">H", raw[3 + addr_len:5 + addr_len])[0]
    key = raw[5 + addr_len:]
    if not _valid_dc(dc_id) or not any(key):
        raise ValueError("gramjs: bad dc_id or empty auth key")
    return Session("gramjs", dc_id, key, address=address, port=port)


def parse_pyrogram(s):
    raw = _b64decode_padded(s, urlsafe=True)
    if len(raw) == 271:  # >BI?256sQ?
        dc_id, api_id, test_mode, key, user_id, is_bot = struct.unpack(
            ">BI?256sQ?", raw)
    elif len(raw) == 267:  # >B?256sQ?
        dc_id, test_mode, key, user_id, is_bot = struct.unpack(
            ">B?256sQ?", raw)
        api_id = None
    elif len(raw) == 263:  # >B?256sI?
        dc_id, test_mode, key, user_id, is_bot = struct.unpack(
            ">B?256sI?", raw)
        api_id = None
    else:
        raise ValueError("pyrogram: bad length %d" % len(raw))
    if not _valid_dc(dc_id) or not any(key):
        raise ValueError("pyrogram: bad dc_id or empty auth key")
    return Session("pyrogram", dc_id, key, api_id=api_id or None,
                   user_id=user_id or None, is_bot=is_bot,
                   test_mode=test_mode)


def parse_any(s):
    """Detect the format by shape (Yukki auto-convert rule).

    '1'-prefixed strings are Telethon or GramJS (tried in that
    order — a GramJS address-length prefix does not parse as a
    Telethon IP/port/key of the right total length except by
    collision, and the auth key is identical either way).
    Anything else is tried as Pyrogram.
    """
    s = "".join(s.split())
    if not s:
        raise ValueError("empty session string")
    errors = []
    if s.startswith("1"):
        # Alphabet first: Telethon is urlsafe (-_), GramJS is
        # standard (+/). Then structure: a GramJS string with a
        # 14-char address is 275 bytes — exactly Telethon's
        # IPv6 length — so GramJS is tried first; a real
        # Telethon IPv6 key does not decode as a GramJS
        # address-length + printable-IP address.
        if "-" in s or "_" in s:
            parsers = (parse_telethon, parse_gramjs)
        elif "+" in s or "/" in s:
            parsers = (parse_gramjs, parse_telethon)
        else:
            parsers = (parse_gramjs, parse_telethon)
        for parser in parsers:
            try:
                return parser(s)
            except Exception as exc:  # noqa: BLE001 - detection
                errors.append(str(exc))
    try:
        return parse_pyrogram(s)
    except Exception as exc:  # noqa: BLE001 - detection
        errors.append(str(exc))
    raise ValueError("unrecognised session string format (%s)"
                     % "; ".join(errors))


def encode_telethon(sess):
    address, port = sess.address_or_default()
    ip = ipaddress.ip_address(address).packed
    raw = struct.pack(">B{}sH256s".format(len(ip)),
                      sess.dc_id, ip, port, sess.auth_key)
    return "1" + base64.urlsafe_b64encode(raw).decode("ascii")


def encode_gramjs(sess):
    address, port = sess.address_or_default()
    addr = address.encode("utf-8")
    raw = (bytes([sess.dc_id]) + struct.pack(">H", len(addr)) + addr
           + struct.pack(">H", port) + sess.auth_key)
    return "1" + base64.b64encode(raw).decode("ascii")


def encode_pyrogram(sess, api_id=None, user_id=None, is_bot=None):
    api_id = api_id if api_id is not None else (sess.api_id or 0)
    user_id = user_id if user_id is not None else (sess.user_id or 0)
    is_bot = sess.is_bot if is_bot is None else is_bot
    raw = struct.pack(">BI?256sQ?", sess.dc_id, api_id, sess.test_mode,
                      sess.auth_key, user_id, is_bot)
    return base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")


ENCODERS = {
    "telethon": lambda s, a: encode_telethon(s),
    "gramjs": lambda s, a: encode_gramjs(s),
    "pyrogram": lambda s, a: encode_pyrogram(
        s, api_id=a.api_id, user_id=a.user_id, is_bot=a.is_bot),
}


def read_input():
    env = os.environ.get("PARLAY_SESSION_STRING", "").strip()
    if env:
        return env
    if sys.stdin.isatty():
        sys.stderr.write("paste the session string, then EOF (Ctrl-D):\n")
    return sys.stdin.read()


def describe(sess):
    lines = [
        "format:      %s" % sess.format,
        "dc_id:       %d" % sess.dc_id,
        "auth_key:    256 bytes, sha256:%s (fingerprint only)"
        % sess.fingerprint(),
    ]
    if sess.address:
        lines.append("address:     %s:%d" % (sess.address, sess.port or 0))
    if sess.api_id:
        lines.append("api_id:      %d" % sess.api_id)
    if sess.user_id:
        lines.append("user_id:     %d" % sess.user_id)
    if sess.is_bot:
        lines.append("is_bot:      true")
    if sess.test_mode:
        lines.append("test_mode:   true")
    lines.append(
        "note: TDLib (Parlay's assistant) cannot import a string "
        "session; use scripts/tdlib_login.py for the assistant.")
    return "\n".join(lines)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Inspect/convert a Telegram session string "
                    "(any format). Input via stdin or "
                    "$PARLAY_SESSION_STRING, never argv.")
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("inspect", help="detect format and describe it")
    conv = sub.add_parser("convert", help="convert to another format")
    conv.add_argument("--to", required=True,
                      choices=sorted(ENCODERS), help="target format")
    conv.add_argument("--out", required=True,
                      help="output file (written mode 0600)")
    conv.add_argument("--api-id", type=int, default=None)
    conv.add_argument("--user-id", type=int, default=None)
    conv.add_argument("--is-bot", action="store_true", default=None)
    args = parser.parse_args(argv)

    try:
        sess = parse_any(read_input())
    except ValueError as exc:
        sys.stderr.write("session_import: %s\n" % exc)
        return 1
    print(describe(sess))
    if args.cmd == "convert":
        try:
            converted = ENCODERS[args.to](sess, args)
        except ValueError as exc:
            sys.stderr.write("session_import: %s\n" % exc)
            return 1
        # Round-trip check before writing anything.
        back = parse_any(converted)
        if back.auth_key != sess.auth_key or back.dc_id != sess.dc_id:
            sys.stderr.write(
                "session_import: conversion round-trip mismatch, "
                "nothing written\n")
            return 1
        fd = os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        try:
            os.write(fd, (converted + "\n").encode("ascii"))
        finally:
            os.close(fd)
        os.chmod(args.out, 0o600)
        print("converted:   %s -> %s, written to %s (mode 0600)"
              % (sess.format, args.to, args.out))
    return 0


if __name__ == "__main__":
    sys.exit(main())

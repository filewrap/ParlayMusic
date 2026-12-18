"""Vendored segno 1.6.6 QR encoder (BSD, see LICENSE).

Only consts/encoder/utils are vendored — enough to build a QR matrix
with zero pip/binary dependencies, so tdlib_login.py can render a
scannable QR in any terminal. Upstream: https://github.com/heuer/segno
"""
from . import consts, encoder  # noqa: F401


def qr_matrix(text):
    """Return the QR module matrix for text as list of bytearray rows
    (1 = dark), ECC level M, byte mode, smallest fitting version."""
    code = encoder.encode(text.encode("utf-8"), error="m", mode="byte",
                          boost_error=False)
    return [bytearray(row) for row in code.matrix]

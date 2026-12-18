#!/usr/bin/env python3
"""PID receipts for the bare-metal launchers (Linux only)."""

import argparse
import os
from pathlib import Path
import re
import select
import signal
import sys
import tempfile


def identity(pid):
    """Read a per-boot process identity, not the command line or environment."""
    proc = Path("/proc") / str(pid)
    boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    # stat field 2 is parenthesized and may itself contain spaces or ')'.
    fields = (proc / "stat").read_text().rsplit(")", 1)[1].split()
    if fields[0] in {"Z", "X"}:
        raise ProcessLookupError(pid)
    return boot, fields[19], proc.stat().st_uid


def record(path, pid):
    if pid < 2:
        raise ValueError("invalid service PID")
    boot, started, uid = identity(pid)
    if uid != os.geteuid():
        raise PermissionError("service PID belongs to another user")
    with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False) as f:
        tmp = Path(f.name)
        try:
            f.write(f"{pid} {boot} {started} {uid}\n")
            f.flush()
            tmp.replace(path)
        finally:
            tmp.unlink(missing_ok=True)


def inspect(path, operation):
    """Return 0 for owned/running or stopped; 1 for stale; 2 for unsafe."""
    try:
        with path.open() as f:
            receipt = f.read(256).split()
    except FileNotFoundError:
        return 1
    if len(receipt) == 1 and receipt[0].isdigit():
        # Old versions recorded only a PID. Never convert that into
        # permission to signal; upgrade after normal managed shutdown.
        if int(receipt[0]) > 1 and (Path("/proc") / receipt[0]).exists():
            print("legacy PID record; verify/stop the original service manually", file=sys.stderr)
            return 2
        return 1
    if len(receipt) != 4:
        raise ValueError("invalid service receipt")
    pid, boot, started, uid = receipt
    if not (re.fullmatch(r"[1-9][0-9]{0,9}", pid) and int(pid) > 1
            and re.fullmatch(r"[0-9a-f-]{36}", boot)
            and started.isascii() and started.isdigit()
            and uid.isascii() and uid.isdigit()):
        raise ValueError("invalid service receipt")
    pid, uid = int(pid), int(uid)
    fd = None
    try:
        if operation == "stop":
            # Acquire the stable kernel handle BEFORE validating the
            # receipt. After exit, that handle cannot signal a reused PID.
            fd = os.pidfd_open(pid)
        if uid != os.geteuid() or identity(pid) != (boot, started, uid):
            return 1
        if operation == "status":
            print(pid)
            return 0
        signal.pidfd_send_signal(fd, signal.SIGTERM)
        poller = select.poll()
        poller.register(fd, select.POLLIN)
        if not poller.poll(15000):
            print("still running after SIGTERM; no forced kill attempted", file=sys.stderr)
            return 2
        return 0
    except (FileNotFoundError, ProcessLookupError):
        return 1
    finally:
        if fd is not None:
            os.close(fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=["record", "status", "stop"])
    parser.add_argument("file", type=Path)
    parser.add_argument("pid", nargs="?", type=int)
    args = parser.parse_args()
    try:
        if args.operation == "record":
            record(args.file, args.pid or 0)
            return 0
        return inspect(args.file, args.operation)
    except (OSError, ValueError, IndexError, AttributeError) as exc:
        print(f"cannot safely {args.operation} {args.file.name}: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())

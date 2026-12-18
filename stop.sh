#!/usr/bin/env bash
# Gracefully stop only processes recorded by this checkout's start.sh.
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

if [ ! -d "$ROOT/run" ]; then
    echo "No Parlay launch records."
    exit 0
fi
exec 9>"$ROOT/run/.launcher.lock"
flock -n 9 || { echo "Another Parlay start/stop is active." >&2; exit 1; }

printf '%-12s %s\n' "SERVICE" "RESULT"
FAIL=0
for name in core backend ml slskd pot; do
    pidf="$ROOT/run/$name.pid"
    [ -f "$pidf" ] || continue
    python3 "$ROOT/scripts/service-pid.py" stop "$pidf"
    case $? in
        0) result="stopped"; rm -f "$pidf" ;;
        1) result="no owned process running (stale receipt)"; rm -f "$pidf" ;;
        *) result="not stopped; receipt kept for review"; FAIL=1 ;;
    esac
    printf '%-12s %s\n' "$name" "$result"
done
exit "$FAIL"

#!/usr/bin/env bash
# verify-po-token.sh — prove (or refute) PO-token acceptance on a
# real host, for BOTH token paths the backend uses:
#
#   1. ANDROID_VR InnerTube player with
#      serviceIntegrityDimensions.poToken (resolver.fetchVideo)
#   2. yt-dlp android_vr player with "android_vr.player+<token>"
#      (the mweb leg was removed step 9 E2E: mweb returns
#      storyboard-only formats on the VPS, token or not)
#      (scripts/yt_dlp_worker.py via pot.FormatPlayer)
#
# Each path is run WITH the minted token and tokenless (baseline),
# and a resolve only counts when real bytes come back: the first
# 64 KiB of the audio stream URL must answer HTTP 200/206. If the
# tokenless baseline also succeeds, the token path working is
# necessary but acceptance is not isolated — the summary says so
# plainly instead of claiming proof it does not have.
#
# The token value is never printed (length only) and never stored.
#
# Run on the VPS (bare metal, sidecar from ./start.sh):
#   ./scripts/verify-po-token.sh
#   VIDEO_ID=<11-char id> ./scripts/verify-po-token.sh
#
# Run against the compose stack (sidecar is internal-only, so run
# inside the backend container's network, repo mounted read-only
# so the script can read the backend's InnerTube key file):
#   docker compose up -d bgutil backend-go
#   docker compose run --rm --no-deps \
#       -v "$PWD:/repo:ro" -e ROOT=/repo \
#       -e POT_URL=http://bgutil:4416 \
#       -e YTDLP_PYTHON=/app/scripts/yt-dlp-venv/bin/python \
#       --entrypoint sh backend-go /repo/scripts/verify-po-token.sh
#
# Env:
#   VIDEO_ID      video to resolve (default dQw4w9WgXcQ)
#   POT_URL       bgutil base URL (default http://127.0.0.1:4416)
#   YTDLP_PYTHON  python with yt_dlp (default: scripts/yt-dlp-venv
#                 python when present, else python3)
#
# Exit: 0 = both token paths resolved + fetched bytes;
#       1 = anything else (read the summary).
set -u
ROOT="${ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." 2>/dev/null && pwd || pwd)}"
export VIDEO_ID="${VIDEO_ID:-dQw4w9WgXcQ}"
export POT_URL="${POT_URL:-http://127.0.0.1:4416}"
if [ -z "${YTDLP_PYTHON:-}" ]; then
    if [ -x "$ROOT/scripts/yt-dlp-venv/bin/python" ]; then
        YTDLP_PYTHON="$ROOT/scripts/yt-dlp-venv/bin/python"
    else
        YTDLP_PYTHON="python3"
    fi
fi
export YTDLP_PYTHON ROOT
exec "$YTDLP_PYTHON" - <<'PYEOF'
import json, os, re, sys, urllib.request, urllib.error

VIDEO = os.environ["VIDEO_ID"]
POT = os.environ["POT_URL"].rstrip("/")
ROOT = os.environ.get("ROOT", ".")
UA = ("Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/122.0.0.0 Mobile Safari/537.36")
results = {}

def record(name, ok, detail):
    results[name] = ok
    print(f"[{'OK ' if ok else 'FAIL'}] {name}: {detail}")

def http_json(url, payload=None, headers=None, timeout=60):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, headers={
        "Content-Type": "application/json", "User-Agent": UA, **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, json.loads(r.read().decode())
    except urllib.error.HTTPError as e:
        try:
            return e.code, json.loads(e.read().decode())
        except Exception:
            return e.code, {}

def fetch_bytes(url):
    """First 64 KiB of a stream URL -> (http_status, byte_count)."""
    req = urllib.request.Request(url, headers={
        "User-Agent": UA, "Range": "bytes=0-65535"})
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return r.status, len(r.read(65536))
    except urllib.error.HTTPError as e:
        return e.code, 0
    except Exception:
        return 0, 0

def innertube_key():
    # Read the key the backend itself uses; never print it.
    path = os.path.join(ROOT, "services/backend-go/internal/resolver/youtube_key.go")
    try:
        m = re.search(r'innerTubeKey\s*=\s*"([^"]+)"', open(path).read())
        if m:
            return m.group(1)
    except OSError:
        pass
    return os.environ.get("YT_INNERTUBE_KEY", "")

# 1. Sidecar ping + mint (token stays in memory, length only).
try:
    status, _ = http_json(POT + "/ping", timeout=5)
    record("sidecar ping", status == 200, f"GET {POT}/ping -> HTTP {status}")
except Exception as e:
    record("sidecar ping", False, f"GET {POT}/ping failed: {e}")
    print("SUMMARY: sidecar unreachable — start it (./start.sh or docker compose up -d bgutil) and re-run.")
    sys.exit(1)

status, body = http_json(POT + "/get_pot", {
    "content_binding": VIDEO, "bypass_cache": True,
    "innertube_context": {"client": {
        "clientName": "WEB", "clientVersion": "2.20250101.01.00"}}})
token = body.get("poToken", "") if isinstance(body, dict) else ""
record("mint", bool(token),
       f"POST /get_pot -> HTTP {status}, token length {len(token)} (value not printed)")
if not token:
    print("SUMMARY: mint failed; nothing else can be verified.")
    sys.exit(1)

# 2. ANDROID_VR player, with token and tokenless.
def android_vr(with_token):
    payload = {"context": {"client": {
        "clientName": "ANDROID_VR", "clientVersion": "1.62.27"}},
        "videoId": VIDEO}
    if with_token:
        payload["serviceIntegrityDimensions"] = {"poToken": token}
    status, body = http_json(
        f"https://m.youtube.com/youtubei/v1/player?key={innertube_key()}", payload)
    play = (body.get("playabilityStatus") or {}).get("status", "?")
    formats = ((body.get("streamingData") or {}).get("adaptiveFormats") or [])
    url = next((f["url"] for f in formats
                if f.get("itag") in (251, 140) and f.get("url")), "")
    if status != 200 or play != "OK" or not url:
        return False, f"HTTP {status}, playability={play}, audio_url={'yes' if url else 'no'}"
    code, n = fetch_bytes(url)
    return code in (200, 206) and n > 0, \
        f"HTTP {status}, playability=OK, stream fetch HTTP {code}, {n} bytes"

for label, with_token in (("ANDROID_VR + poToken", True),
                          ("ANDROID_VR tokenless (baseline)", False)):
    try:
        ok, detail = android_vr(with_token)
    except Exception as e:
        ok, detail = False, str(e)
    record(label, ok, detail)

# 3. yt-dlp android_vr, with android_vr.player+ token and tokenless.
def ytdlp_android_vr(with_token):
    import yt_dlp
    args = {"player_client": ["android_vr"]}
    if with_token:
        args["po_token"] = ["android_vr.player+" + token]
    # format must match the production daemon (yt_dlp_worker.py):
    # yt-dlp's default bestvideo+bestaudio selector can fail with
    # "Requested format is not available" on adaptive-only format
    # lists — that failure says nothing about PO-token acceptance.
    opts = {"quiet": True, "no_warnings": True, "noplaylist": True,
            "format": "251/bestaudio/best",
            "socket_timeout": 30, "extractor_args": {"youtube": args}}
    with yt_dlp.YoutubeDL(opts) as ydl:
        info = ydl.extract_info(
            f"https://www.youtube.com/watch?v={VIDEO}", download=False)
    url = ""
    for f in info.get("formats") or []:
        if f.get("format_id") in ("251", "140") and f.get("url"):
            url = f["url"]
            break
    if not url:
        return False, f"yt-dlp {yt_dlp.version.__version__}: no itag 251/140 audio URL"
    code, n = fetch_bytes(url)
    return code in (200, 206) and n > 0, \
        f"yt-dlp {yt_dlp.version.__version__}, stream fetch HTTP {code}, {n} bytes"

for label, with_token in (("yt-dlp android_vr + android_vr.player+token", True),
                          ("yt-dlp android_vr tokenless (baseline)", False)):
    try:
        ok, detail = ytdlp_android_vr(with_token)
    except Exception as e:
        ok, detail = False, f"{type(e).__name__}: {str(e)[:200]}"
    record(label, ok, detail)

# Summary — honest about what was and was not isolated.
tok_ok = results.get("ANDROID_VR + poToken") and results.get("yt-dlp android_vr + android_vr.player+token")
base_ok = results.get("ANDROID_VR tokenless (baseline)") or results.get("yt-dlp android_vr tokenless (baseline)")
print()
if tok_ok and not base_ok:
    print("SUMMARY: PASS — both token paths resolve + fetch bytes, tokenless does not. "
          "Token acceptance is isolated on this host/IP.")
elif tok_ok and base_ok:
    print("SUMMARY: PASS (not isolated) — both token paths resolve + fetch bytes, but a "
          "tokenless baseline also works on this host/IP, so acceptance is consistent "
          "with the evidence, not proven by it. Re-run where tokenless fails (datacenter IP).")
else:
    print("SUMMARY: FAIL — at least one token path did not resolve/fetch. "
          "Check po.status (last_403_path/kind) and docs/PO-TOKEN.md before changing clients.")
sys.exit(0 if tok_ok else 1)
PYEOF

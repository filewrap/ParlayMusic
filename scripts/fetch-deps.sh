#!/usr/bin/env bash
# fetch-deps.sh — reproducible native dependencies for a fresh clone.
#
# Parlay links two native libraries that are NOT in git (phase4/ and
# refs/ are gitignored):
#
#   * TDLib 1.8.69        -> phase4/tdlib-src/build/libtdjson.so.1.8.69
#     (the exact path services/core-cpp/CMakeLists.txt defaults to)
#   * ntgcalls 3.0.5      -> refs/ntgcalls/shared-output/{lib,include}
#     (patched with patches/ntgcalls-opus-encoder; the exact path the
#     Go cgo flags in services/backend-go/internal/voice point at)
#
# Why pinned-source builds, not official artifacts:
#   * TDLib publishes no official Linux libtdjson artifact and no
#     v1.8.69 git tag (tags jump v1.8.0 -> v1.8.71). 1.8.69 is the
#     version string between the "Update version to 1.8.69" commit
#     (2026-10-21) and "Update version to 1.8.70" (2026-11-08). We pin
#     the 1.8.69 version-bump commit itself; its td_api.tl is vendored
#     verbatim at contracts/td_api.tl and this script refuses to build
#     if the extracted schema differs from the vendored copy.
#   * ntgcalls v3.0.5 does publish linux-x86_64 shared_libs zips, but
#     stock 3.0.5 has no Opus-encoder C API (ntg_opus_*) — Parlay's
#     local patch adds it, on top of base rev a54e57f (9 commits past
#     the v3.0.5 tag, still reporting version 3.0.5; see
#     patches/ntgcalls-opus-encoder/README.md). An official zip would
#     silently drop that API, so ntgcalls is always built from the
#     pinned source + the committed patch.
#
# Every download is a GitHub archive tarball of an exact commit,
# verified against a pinned SHA-256 before extraction; a mismatch
# fails loudly and extracts nothing. (GitHub archive bytes are not
# contractually immutable — if GitHub ever regenerates them, this
# script fails on checksum and the pin below must be re-verified
# against the commit contents before updating, never blindly.)
#
# Usage:
#   scripts/fetch-deps.sh [all|tdlib|ntgcalls] [--download-only] [--force]
#     all (default)   fetch + build both libraries
#     tdlib|ntgcalls  fetch + build just one
#     --download-only download, checksum-verify and extract sources
#                     (and apply the ntgcalls patch); build nothing
#     --force         rebuild even if the artifact + pin marker match
#
# Idempotent: a library whose artifact exists next to a pin marker
# naming the exact pinned commit + tarball checksum is left alone.
#
# Platform: Debian/Ubuntu x86_64. Build prerequisites are checked
# UP FRONT (before any download) and every missing package is listed
# with one exact apt line — the VPS proof (step 0) hit cmake/gperf,
# then ALSA/Pulse, then the X11 family one failed build at a time:
#   TDLib:    cmake g++ make gperf libssl-dev zlib1g-dev
#   ntgcalls: cmake make python3 libasound2-dev libpulse-dev
#             libx11-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxcomposite-dev libxcursor-dev libxi-dev libxtst-dev
#             (plus network for its vendored clang download)
#   both:     curl tar sha256sum patch
#
# Proxy: curl honours http_proxy/https_proxy (and the uppercase
# forms) from the environment, e.g.
#   http_proxy=http://hatch-egress-proxy:3128 \
#   https_proxy=http://hatch-egress-proxy:3128 scripts/fetch-deps.sh
# Docker builds pass these through as build args (docker-compose.yml).
#
# Parallelism: PARLAY_DEPS_JOBS (default: nproc, capped at 8 — TDLib
# and ntgcalls links are memory-hungry).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# --- pins -------------------------------------------------------------------
TDLIB_VERSION="1.8.69"
TDLIB_COMMIT="0e88653dcbf4e44c73cb655a05b58cd749a91169"   # "Update version to 1.8.69."
TDLIB_TARBALL_URL="https://github.com/tdlib/td/archive/${TDLIB_COMMIT}.tar.gz"
TDLIB_TARBALL_SHA256="b1d36d7ddb52efe3ab19842e6e5bda602b463d2bfea55aaffeb3b0f94e152737"
# contracts/td_api.tl, byte-identical to td/generate/scheme/td_api.tl
# at TDLIB_COMMIT (verified 2026-12-09).
TD_API_TL_SHA256="d8c530565eb7b908ee7f40580ccc468670ac87b0f6f4a8c141f84e25dcb6a2e9"

NTG_VERSION="3.0.5"
NTG_COMMIT="a54e57f0e4755d642153b846156edfde3275d15d"     # patched-3.0.5 base rev
NTG_TARBALL_URL="https://github.com/pytgcalls/ntgcalls/archive/${NTG_COMMIT}.tar.gz"
NTG_TARBALL_SHA256="7c56c3206eb27271ac10d6965175232beb79e6209128f7ca0ca1e33ba9f00e2a"
# Submodules at NTG_COMMIT (archive tarballs do not carry them;
# configure requires deps/oboe + deps/pybind11 LICENSE files).
NTG_OBOE_COMMIT="a81bb9f87d4105b84b682685d3bfbb5beca371d1"
NTG_OBOE_URL="https://github.com/google/oboe/archive/${NTG_OBOE_COMMIT}.tar.gz"
NTG_OBOE_SHA256="9b7d46ceb72fb7b097582306dcbbf04f3a24ce5fd2257f471a7034c72e1046ed"
NTG_PYBIND11_COMMIT="b0fa039cfdf22618599127fe52e70ad291d691e3"
NTG_PYBIND11_URL="https://github.com/pybind/pybind11/archive/${NTG_PYBIND11_COMMIT}.tar.gz"
NTG_PYBIND11_SHA256="788fcc21209666cc9c87dd97b4d727538179e1ab1c04b0e1153e781899365620"
NTG_PATCH="patches/ntgcalls-opus-encoder/ntgcalls-opus-encoder.patch"
NTG_PATCH_SHA256="643a2a8393f44f8e9820cff4da1e653bc5b8e8303da2fbe7b5d26b54b48b806e"

TDLIB_DIR="$ROOT/phase4/tdlib-src"
TDLIB_SO="$TDLIB_DIR/build/libtdjson.so.${TDLIB_VERSION}"
NTG_DIR="$ROOT/refs/ntgcalls"
NTG_SO="$NTG_DIR/shared-output/lib/libntgcalls.so"

say()  { printf '==> %s\n' "$*"; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

TARGET="all"
DOWNLOAD_ONLY=0
FORCE=0
for arg in "$@"; do
    case "$arg" in
        all|tdlib|ntgcalls) TARGET="$arg" ;;
        --download-only)    DOWNLOAD_ONLY=1 ;;
        --force)            FORCE=1 ;;
        -h|--help)          sed -n '2,60p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) fail "unknown argument: $arg (expected all|tdlib|ntgcalls [--download-only] [--force])" ;;
    esac
done

[ "$(uname -m)" = "x86_64" ] || fail "unsupported arch $(uname -m); pins are for Debian/Ubuntu x86_64"

# --- prerequisites, all of them, before any download -----------------------
# A build that dies at 74% on a missing header wastes the whole
# compile; list every missing package once, up front.
MISSING_PKGS=()
need_cmd() { command -v "$1" >/dev/null 2>&1 || MISSING_PKGS+=("$2"); }
need_hdr() { [ -f "$1" ] || MISSING_PKGS+=("$2"); }
need_cmd curl curl; need_cmd tar tar; need_cmd sha256sum coreutils
if [ "$TARGET" = "all" ] || [ "$TARGET" = "ntgcalls" ]; then
    need_cmd patch patch
fi
if [ "$DOWNLOAD_ONLY" -eq 0 ]; then
    need_cmd cmake cmake; need_cmd make make
    if [ "$TARGET" = "all" ] || [ "$TARGET" = "tdlib" ]; then
        need_cmd g++ g++
        need_cmd gperf gperf
        need_hdr /usr/include/openssl/ssl.h libssl-dev
        need_hdr /usr/include/zlib.h zlib1g-dev
    fi
    if [ "$TARGET" = "all" ] || [ "$TARGET" = "ntgcalls" ]; then
        need_cmd python3 python3
        need_hdr /usr/include/alsa/asoundlib.h libasound2-dev
        need_hdr /usr/include/pulse/pulseaudio.h libpulse-dev
        for hdr_pkg in \
            "/usr/include/X11/Xlib.h libx11-dev" \
            "/usr/include/X11/extensions/Xext.h libxext-dev" \
            "/usr/include/X11/extensions/Xfixes.h libxfixes-dev" \
            "/usr/include/X11/extensions/Xdamage.h libxdamage-dev" \
            "/usr/include/X11/extensions/Xrandr.h libxrandr-dev" \
            "/usr/include/X11/extensions/Xcomposite.h libxcomposite-dev" \
            "/usr/include/X11/Xcursor/Xcursor.h libxcursor-dev" \
            "/usr/include/X11/extensions/XInput2.h libxi-dev" \
            "/usr/include/X11/extensions/XTest.h libxtst-dev"; do
            need_hdr ${hdr_pkg%% *} ${hdr_pkg##* }
        done
    fi
fi
if [ "${#MISSING_PKGS[@]}" -gt 0 ]; then
    # Dedupe, keep order.
    UNIQ_PKGS=()
    for pkg in "${MISSING_PKGS[@]}"; do
        case " ${UNIQ_PKGS[*]:-} " in *" $pkg "*) ;; *) UNIQ_PKGS+=("$pkg") ;; esac
    done
    fail "missing build prerequisites: ${UNIQ_PKGS[*]}
Install them all with:
  sudo apt-get update && sudo apt-get install -y ${UNIQ_PKGS[*]}"
fi
# ntgcalls 3.0.5's CMakeLists requires CMake >= 3.27 (Debian bookworm
# ships 3.25 — the step 9 fresh-clone Docker build died at configure
# after downloading everything). Fail up front with the fix instead.
if [ "$DOWNLOAD_ONLY" -eq 0 ] && { [ "$TARGET" = "all" ] || [ "$TARGET" = "ntgcalls" ]; }; then
    CMAKE_VER="$(cmake --version 2>/dev/null | head -1 | sed 's/[^0-9.]*//g')"
    CMAKE_MAJOR="${CMAKE_VER%%.*}"; CMAKE_MINOR="${CMAKE_VER#*.}"; CMAKE_MINOR="${CMAKE_MINOR%%.*}"
    if [ "${CMAKE_MAJOR:-0}" -lt 3 ] || { [ "${CMAKE_MAJOR:-0}" -eq 3 ] && [ "${CMAKE_MINOR:-0}" -lt 27 ]; }; then
        fail "cmake >= 3.27 required for ntgcalls (found ${CMAKE_VER:-unknown}).
Install a newer one, e.g.:  pip install --break-system-packages 'cmake==3.31.6'
(the backend-go Dockerfile does exactly this in its ntgcalls stage)"
    fi
fi
say "prerequisites OK (target=$TARGET download_only=$DOWNLOAD_ONLY)"

JOBS="${PARLAY_DEPS_JOBS:-$(nproc 2>/dev/null || echo 2)}"
[ "$JOBS" -gt 8 ] 2>/dev/null && JOBS=8
[ "$JOBS" -ge 1 ] 2>/dev/null || JOBS=2

CACHE_DIR="${PARLAY_DEPS_CACHE:-$ROOT/.deps-cache}"
mkdir -p "$CACHE_DIR"

# download <url> <sha256> <dest-file>
# Reuses a cached file only if its checksum already matches; a
# checksum mismatch after download deletes the file and fails.
download() {
    local url="$1" want="$2" dest="$3" got
    if [ -f "$dest" ]; then
        got="$(sha256sum "$dest" | awk '{print $1}')"
        if [ "$got" = "$want" ]; then
            say "cached, checksum OK: $(basename "$dest")"
            return 0
        fi
        say "cached file checksum mismatch, re-downloading: $(basename "$dest")"
        rm -f "$dest"
    fi
    say "downloading $url"
    curl -fL --retry 3 --connect-timeout 30 -o "$dest.part" "$url" \
        || { rm -f "$dest.part"; fail "download failed: $url"; }
    got="$(sha256sum "$dest.part" | awk '{print $1}')"
    if [ "$got" != "$want" ]; then
        rm -f "$dest.part"
        fail "SHA-256 mismatch for $url
  expected: $want
  got:      $got
Refusing to extract. If GitHub regenerated the archive, re-verify the
contents against the pinned commit before updating the pin in $0."
    fi
    mv "$dest.part" "$dest"
    say "checksum OK: $(basename "$dest") ($want)"
}

# extract <tarball> <dest-dir> — tarball has one top-level dir, stripped.
# Extracts to a temp sibling first so a failed extract never leaves a
# half-tree that later runs mistake for a good one.
extract() {
    local tarball="$1" dest="$2" tmp="${2}.extract-tmp"
    rm -rf "$tmp"
    mkdir -p "$tmp"
    tar -xzf "$tarball" -C "$tmp" --strip-components=1 \
        || { rm -rf "$tmp"; fail "failed to extract $tarball"; }
    rm -rf "$dest"
    mkdir -p "$(dirname "$dest")"
    mv "$tmp" "$dest"
}

# pin marker: records exactly what a tree/artifact was built from.
marker_matches() {  # <marker-file> <expected-content>
    [ -f "$1" ] && [ "$(cat "$1")" = "$2" ]
}
write_marker() { printf '%s\n' "$2" > "$1"; }

# --- TDLib ------------------------------------------------------------------
fetch_tdlib() {
    local marker="$TDLIB_DIR/.parlay-deps-pin"
    local want="tdlib ${TDLIB_VERSION} commit=${TDLIB_COMMIT} tarball_sha256=${TDLIB_TARBALL_SHA256}"
    if [ "$FORCE" -eq 0 ] && [ "$DOWNLOAD_ONLY" -eq 0 ] \
       && [ -f "$TDLIB_SO" ] && marker_matches "$marker" "$want"; then
        say "TDLib ${TDLIB_VERSION} already built at pinned commit; skipping (use --force to rebuild)"
        return 0
    fi

    # The vendored schema is the contract the rich emitter is checked
    # against; never build a TDLib whose schema differs from it.
    [ -f "$ROOT/contracts/td_api.tl" ] || fail "contracts/td_api.tl missing (vendored TDLib ${TDLIB_VERSION} schema)"
    local schema_sha
    schema_sha="$(sha256sum "$ROOT/contracts/td_api.tl" | awk '{print $1}')"
    [ "$schema_sha" = "$TD_API_TL_SHA256" ] \
        || fail "contracts/td_api.tl checksum mismatch: expected $TD_API_TL_SHA256, got $schema_sha"

    local tarball="$CACHE_DIR/td-${TDLIB_COMMIT}.tar.gz"
    download "$TDLIB_TARBALL_URL" "$TDLIB_TARBALL_SHA256" "$tarball"

    if [ "$FORCE" -eq 1 ] || ! marker_matches "$marker" "$want" \
       || [ ! -f "$TDLIB_DIR/td/generate/scheme/td_api.tl" ]; then
        say "extracting TDLib ${TDLIB_VERSION} ($TDLIB_COMMIT) to phase4/tdlib-src"
        # Preserve an existing build/ only when the pin is unchanged;
        # extract() replaces the tree, so stash build output aside.
        local saved_build=""
        if [ "$FORCE" -eq 0 ] && marker_matches "$marker" "$want" && [ -d "$TDLIB_DIR/build" ]; then
            saved_build="$CACHE_DIR/tdlib-build-saved"
            rm -rf "$saved_build"; mv "$TDLIB_DIR/build" "$saved_build"
        fi
        extract "$tarball" "$TDLIB_DIR"
        if [ -n "$saved_build" ]; then mv "$saved_build" "$TDLIB_DIR/build"; fi
        write_marker "$marker" "$want"
    else
        say "TDLib source already extracted at pinned commit"
    fi

    grep -q "^project(TDLib VERSION ${TDLIB_VERSION} " "$TDLIB_DIR/CMakeLists.txt" \
        || fail "extracted TDLib CMakeLists.txt does not declare VERSION ${TDLIB_VERSION}"
    cmp -s "$ROOT/contracts/td_api.tl" "$TDLIB_DIR/td/generate/scheme/td_api.tl" \
        || fail "extracted td_api.tl differs from vendored contracts/td_api.tl — schema drift, refusing to build"
    say "vendored contracts/td_api.tl == TDLib ${TDLIB_VERSION} schema at $TDLIB_COMMIT"

    if [ "$DOWNLOAD_ONLY" -eq 1 ]; then
        say "TDLib download-only: source ready at phase4/tdlib-src (not built)"
        return 0
    fi


    say "building libtdjson.so.${TDLIB_VERSION} (target tdjson, -j$JOBS; first build takes several minutes)"
    cmake -S "$TDLIB_DIR" -B "$TDLIB_DIR/build" -DCMAKE_BUILD_TYPE=Release
    cmake --build "$TDLIB_DIR/build" --target tdjson -j"$JOBS"
    [ -f "$TDLIB_SO" ] || fail "expected $TDLIB_SO missing after build"
    if command -v nm >/dev/null 2>&1; then
        local sym
        for sym in td_json_client_create td_create_client_id td_execute td_receive td_send; do
            # grep -c, not -q: pipefail + early grep exit SIGPIPEs nm.
            [ "$(nm -D "$TDLIB_SO" | grep -c " T $sym\$")" -gt 0 ] \
                || fail "$TDLIB_SO lacks required export $sym"
        done
    fi
    say "OK: $TDLIB_SO ($(stat -c%s "$TDLIB_SO") bytes)"
}

# --- ntgcalls ---------------------------------------------------------------
fetch_ntgcalls() {
    local marker="$NTG_DIR/.parlay-deps-pin"
    local want="ntgcalls ${NTG_VERSION} commit=${NTG_COMMIT} tarball_sha256=${NTG_TARBALL_SHA256} patch_sha256=${NTG_PATCH_SHA256}"
    if [ "$FORCE" -eq 0 ] && [ "$DOWNLOAD_ONLY" -eq 0 ] \
       && [ -f "$NTG_SO" ] && marker_matches "$marker" "$want"; then
        say "ntgcalls ${NTG_VERSION} (patched) already built at pinned commit; skipping (use --force to rebuild)"
        return 0
    fi

    [ -f "$ROOT/$NTG_PATCH" ] || fail "patch missing: $NTG_PATCH"
    local patch_sha
    patch_sha="$(sha256sum "$ROOT/$NTG_PATCH" | awk '{print $1}')"
    [ "$patch_sha" = "$NTG_PATCH_SHA256" ] \
        || fail "$NTG_PATCH checksum mismatch: expected $NTG_PATCH_SHA256, got $patch_sha (patch changed? update NTG_PATCH_SHA256 in $0 deliberately)"

    local tarball="$CACHE_DIR/ntgcalls-${NTG_COMMIT}.tar.gz"
    local oboe_tarball="$CACHE_DIR/oboe-${NTG_OBOE_COMMIT}.tar.gz"
    local pybind_tarball="$CACHE_DIR/pybind11-${NTG_PYBIND11_COMMIT}.tar.gz"
    download "$NTG_TARBALL_URL" "$NTG_TARBALL_SHA256" "$tarball"
    download "$NTG_OBOE_URL" "$NTG_OBOE_SHA256" "$oboe_tarball"
    download "$NTG_PYBIND11_URL" "$NTG_PYBIND11_SHA256" "$pybind_tarball"

    if [ "$FORCE" -eq 1 ] || ! marker_matches "$marker" "$want" \
       || [ ! -f "$NTG_DIR/CMakeLists.txt" ]; then
        say "extracting ntgcalls ${NTG_VERSION} ($NTG_COMMIT) to refs/ntgcalls"
        # Keep build outputs/toolchain across a same-pin re-extract.
        local saved=""
        if [ "$FORCE" -eq 0 ] && marker_matches "$marker" "$want" ]; then
            saved="$CACHE_DIR/ntgcalls-saved"
            rm -rf "$saved"; mkdir -p "$saved"
            for d in build-c shared-output deps/clang deps/libwebrtc; do
                [ -e "$NTG_DIR/$d" ] && { mkdir -p "$saved/$(dirname "$d")"; mv "$NTG_DIR/$d" "$saved/$d"; }
            done
        fi
        extract "$tarball" "$NTG_DIR"
        extract "$oboe_tarball" "$NTG_DIR/deps/oboe"
        extract "$pybind_tarball" "$NTG_DIR/deps/pybind11"
        if [ -n "$saved" ]; then
            for d in build-c shared-output deps/clang deps/libwebrtc; do
                if [ -e "$saved/$d" ]; then
                    rm -rf "$NTG_DIR/$d"; mkdir -p "$NTG_DIR/$(dirname "$d")"
                    mv "$saved/$d" "$NTG_DIR/$d"
                fi
            done
            rm -rf "$saved"
        fi
        write_marker "$marker" "$want"
    else
        say "ntgcalls source already extracted at pinned commit"
    fi

    # Apply the Opus-encoder patch (idempotent: reverse dry-run first).
    if patch --dry-run -R -p1 -d "$NTG_DIR" < "$ROOT/$NTG_PATCH" >/dev/null 2>&1; then
        say "ntgcalls Opus patch already applied"
    else
        say "applying $NTG_PATCH"
        patch --dry-run -p1 -d "$NTG_DIR" < "$ROOT/$NTG_PATCH" >/dev/null \
            || fail "Opus patch does not apply cleanly to ntgcalls $NTG_COMMIT"
        patch -p1 -d "$NTG_DIR" < "$ROOT/$NTG_PATCH"
    fi

    if [ "$DOWNLOAD_ONLY" -eq 1 ]; then
        say "ntgcalls download-only: patched source ready at refs/ntgcalls (not built)"
        return 0
    fi

    # The build itself (toolchain download, configure flags, symbol
    # verification) lives in scripts/rebuild-ntgcalls.sh — one build
    # path for tarball trees (here) and git checkouts (manual use).
    say "building patched libntgcalls.so via scripts/rebuild-ntgcalls.sh"
    "$ROOT/scripts/rebuild-ntgcalls.sh"
    [ -f "$NTG_SO" ] || fail "expected $NTG_SO missing after build"
    say "OK: $NTG_SO ($(stat -c%s "$NTG_SO") bytes)"
}

case "$TARGET" in
    tdlib)    fetch_tdlib ;;
    ntgcalls) fetch_ntgcalls ;;
    all)      fetch_tdlib; fetch_ntgcalls ;;
esac

if [ "$DOWNLOAD_ONLY" -eq 1 ]; then
    say "done (download-only): pinned sources verified + extracted, nothing built"
else
    say "done: native deps ready (TDLib $TDLIB_SO, ntgcalls $NTG_SO)"
fi

#!/usr/bin/env bash
# Rebuild the patched libntgcalls.so (Parlay Phase 5, OD-1) from the
# committed patch in patches/ntgcalls-opus-encoder/.
#
# Stock libntgcalls 3.0.5 has no Opus encoder configuration surface;
# the patch adds ntg_opus_set_config / ntg_opus_get_config /
# ntg_opus_set_bitrate (defaults 192000 bps, complexity 10, VBR on,
# FEC off, 20 ms frames) by wrapping WebRTC's builtin audio encoder
# factory. See patches/ntgcalls-opus-encoder/README.md.
#
# Layout: refs/ is gitignored in the outer repo, so a fresh clone
# has no ntgcalls checkout at all. Two source modes, one build path:
#   * scripts/fetch-deps.sh (the fresh-clone/Docker route) extracts a
#     checksum-verified tarball of the pinned commit, fills the
#     oboe/pybind11 submodules, applies the patch, drops a
#     .parlay-deps-pin marker, then calls this script — no .git, so
#     the clone/checkout/submodule/patch steps below are skipped.
#   * Run standalone, this script clones ntgcalls (or reuses an
#     existing checkout), checks out the pinned base rev, and
#     applies the patch itself.
# The build writes straight to
# refs/ntgcalls/shared-output/lib/libntgcalls.so — the exact path
# the Go cgo link uses.
#
# Prerequisites: cmake, make, python3, a C++20 toolchain, and the
# ALSA + PulseAudio + X11 dev headers (the build fails mid-compile
# on alsa/asoundlib.h, pulse/pulseaudio.h, then the X11 family
# without them — scripts/fetch-deps.sh checks all of these up
# front; standalone, install:
#   apt-get install -y cmake make python3 libasound2-dev libpulse-dev libx11-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxcomposite-dev libxcursor-dev libxi-dev libxtst-dev
# On Ubuntu 24.04 libpulse-dev may require downgrading libpulse0 to
# the exact version it depends on; same SONAME, no ABI change.)
#
# Usage: scripts/rebuild-ntgcalls.sh [--clean]
#   --clean: remove the existing build dir first (full rebuild;
#            otherwise the build is incremental — ~15-30 s + link
#            for a patch-only change, ~4 min for the patch itself
#            after headers are installed).
#
# Expected result: refs/ntgcalls/shared-output/lib/libntgcalls.so
# (~98,092,096 bytes on the VPS toolchain, ~98,123,704 bytes in the
# sandbox — the size varies with the vendored clang revision; the
# packaging size pin in scripts/package-release.sh accepts both
# known-good sizes and must be extended if a rebuild produces a new
# one), exporting the 3 ntg_opus_* symbols. The script verifies that
# and fails loudly otherwise.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

NTG_DIR="$ROOT/refs/ntgcalls"
PATCH="$ROOT/patches/ntgcalls-opus-encoder/ntgcalls-opus-encoder.patch"
BASE_REV="a54e57f"
UPSTREAM="https://github.com/pytgcalls/ntgcalls.git"

[ -f "$PATCH" ] || { echo "ERROR: patch missing: $PATCH" >&2; exit 1; }
command -v cmake >/dev/null 2>&1 || { echo "ERROR: cmake not found" >&2; exit 1; }

# Tarball mode: fetch-deps.sh already extracted the pinned commit,
# filled submodules and applied the patch; its marker is the proof.
TARBALL_MODE=0
if [ ! -d "$NTG_DIR/.git" ] && [ -f "$NTG_DIR/.parlay-deps-pin" ] \
   && [ -f "$NTG_DIR/deps/oboe/LICENSE" ] && [ -f "$NTG_DIR/deps/pybind11/LICENSE" ]; then
    TARBALL_MODE=1
    echo "==> ntgcalls source from fetch-deps.sh tarball ($(cat "$NTG_DIR/.parlay-deps-pin"))"
fi

if [ "$TARBALL_MODE" -eq 0 ] && [ ! -d "$NTG_DIR/.git" ]; then
    echo "==> cloning ntgcalls $BASE_REV (refs/ is gitignored; fresh clone has no checkout)"
    mkdir -p "$ROOT/refs"
    # --recurse-submodules: deps/oboe and deps/pybind11 are submodules
    # that configure REQUIRES (cmake/ThirdPartyNotices.cmake reads
    # their LICENSE files). A plain clone leaves them empty and the
    # configure fails with "file failed to open for reading:
    # deps/oboe/LICENSE" (2026-11-05).
    git clone --recurse-submodules "$UPSTREAM" "$NTG_DIR"
fi

cd "$NTG_DIR"
if [ "$TARBALL_MODE" -eq 0 ]; then
    git fetch --quiet origin || true
    git checkout --quiet "$BASE_REV"
    # oboe + pybind11 are git submodules; a fresh clone has EMPTY dirs
    # and configure later fails in ThirdPartyNotices.cmake reading
    # deps/oboe/LICENSE and deps/pybind11/LICENSE. Initialise them here.
    # (No-op when already initialised.)
    echo "==> submodules (oboe, pybind11)"
    git submodule update --init -- deps/oboe deps/pybind11
fi
# The patch must apply cleanly to the pristine base. Detect "already
# applied" from the TREE (reverse-apply check), not from an existing
# .so: after `git checkout -- .` the tree is pristine but a stale
# patched .so may still sit in shared-output, and trusting the .so
# would skip the apply and build unpatched sources (caught only by
# the nm check at the end). The tree is the truth.
if [ "$TARBALL_MODE" -eq 1 ]; then
    # fetch-deps.sh applied the patch with `patch -p1`; prove it from
    # the tree the same way (reverse dry-run), never trust the marker.
    if patch --dry-run -R -p1 < "$PATCH" >/dev/null 2>&1; then
        echo "NOTE: patch already applied in tarball tree (verified by reverse dry-run)"
    else
        echo "ERROR: tarball tree is not patched; re-run scripts/fetch-deps.sh ntgcalls" >&2
        exit 1
    fi
elif git apply --check --reverse "$PATCH" >/dev/null 2>&1; then
    echo "NOTE: patch already applied in tree; skipping git apply"
elif git diff --quiet && [ -z "$(git status --porcelain -- wrtc targets ntgcalls | grep -v '^?? build-c')" ]; then
    echo "==> applying $PATCH"
    git apply --check "$PATCH"
    git apply "$PATCH"
else
    echo "==> working tree already carries changes; skipping git apply (verify below)"
fi

if [ "${1:-}" = "--clean" ]; then
    echo "==> --clean: removing build-c"
    rm -rf build-c
elif [ -f build-c/CMakeCache.txt ]; then
    # CMake loads the toolchain file ONLY on the first configure of a
    # build dir. A cache created by a configure WITHOUT the toolchain
    # file (the old script, or a manual cmake run) records the flag as
    # UNINITIALIZED and silently ignores it on every later run — the
    # configure keeps failing at FindWebRTC.cmake:1 with "Unknown
    # CMake command 'GetProperty'" no matter how many times you pass
    # -DCMAKE_TOOLCHAIN_FILE. Proven in the sandbox 2026-11-05: same
    # build dir, flag added, identical failure; cache line read
    # CMAKE_TOOLCHAIN_FILE:UNINITIALIZED=cmake/Toolchain.cmake. The
    # only cure is a fresh build dir, so detect the stale cache and
    # wipe it automatically. A cache with the toolchain loaded
    # (CMAKE_TOOLCHAIN_FILE:FILEPATH=<abs path>) is kept for an
    # incremental build.
    if ! grep -q "^CMAKE_TOOLCHAIN_FILE:FILEPATH=$NTG_DIR/cmake/Toolchain.cmake\$" build-c/CMakeCache.txt; then
        echo "==> build-c cache has no loaded toolchain file (stale from a configure without it); removing build-c for a fresh configure"
        rm -rf build-c
    fi
fi

# Vendored clang: deps/clang/ is gitignored, so a wiped build host
# has no toolchain at all. FindClang.cmake re-downloads it, but in a
# SILENT execute_process with no RESULT_CHECK — a transient network
# failure is swallowed and the configure then dies at project() with
# the confusing "CMAKE_C_COMPILER: .../deps/clang/bin/clang is not a
# full path to an existing compiler tool" (2026-11-05). When
# update.py is present, run it here with visible output. When it is
# missing entirely (fresh clone), FindClang's GitFile fetches it
# during configure (20 retries) — let that path do its job.
if [ ! -x "$NTG_DIR/deps/clang/bin/clang" ] && [ -f "$NTG_DIR/deps/clang/update.py" ]; then
    command -v python3 >/dev/null 2>&1 || { echo "ERROR: python3 not found (needed to download the vendored clang toolchain)" >&2; exit 1; }
    echo "==> vendored clang missing (deps/clang is gitignored); downloading via deps/clang/update.py"
    python3 "$NTG_DIR/deps/clang/update.py" --output-dir "$NTG_DIR/deps/clang"
fi

# Dev headers: a wiped build host lacks them and the build dies
# mid-compile at ~74% (alsa/asoundlib.h) / ~78% (pulse/pulseaudio.h);
# fail early with the exact fix instead (2026-11-05).
for header in /usr/include/alsa/asoundlib.h /usr/include/pulse/pulseaudio.h /usr/include/X11/Xlib.h /usr/include/X11/extensions/Xext.h /usr/include/X11/extensions/Xfixes.h /usr/include/X11/extensions/Xdamage.h /usr/include/X11/extensions/Xrandr.h /usr/include/X11/extensions/Xcomposite.h /usr/include/X11/Xcursor/Xcursor.h /usr/include/X11/extensions/XInput2.h /usr/include/X11/extensions/XTest.h; do
    [ -f "$header" ] || { echo "ERROR: $header not found; install with: apt-get install -y libasound2-dev libpulse-dev libx11-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxcomposite-dev libxcursor-dev libxi-dev libxtst-dev" >&2; exit 1; }
done

echo "==> configure"
# The toolchain file is REQUIRED, not optional: GetProperty (used by
# every cmake/Find*.cmake) is defined in cmake/PlatformUtils.cmake,
# which is loaded only via cmake/Toolchain.cmake. Without it a fresh
# configure fails at FindWebRTC.cmake:1 with "Unknown CMake command
# 'GetProperty'". It worked in the sandbox only because build-c/
# already had the toolchain file cached from the first configure.
#
# Two more toolchain traps, both proven in the sandbox 2026-11-05 on
# a fresh clone:
#  * FindClang downloads the Chromium clang toolchain via update.py,
#    but it runs it with ${Python_EXECUTABLE}, which is defined
#    NOWHERE in ntgcalls — so the download silently never runs and
#    project() fails with "not a full path to an existing compiler
#    tool". Pass it explicitly.
#  * The extracted clang binaries can land non-executable (mode 660
#    on overlayfs), so the compiler test then fails with "Permission
#    denied". Fix the mode before configuring; and if a fresh
#    download still lands non-executable, the first configure fails
#    at project() — retry once after fixing the mode.
PYTHON_BIN="$(command -v python3 || true)"
[ -n "$PYTHON_BIN" ] || { echo "ERROR: python3 not found (needed to download the Clang toolchain)" >&2; exit 1; }
[ -d "$NTG_DIR/deps/clang/bin" ] && chmod +x "$NTG_DIR/deps/clang/bin/"* 2>/dev/null || true
# Pass the toolchain flag ONLY when the cache does not already have
# it loaded. Re-passing it on a warm tree overwrites the cache's
# FILEPATH entry with UNINITIALIZED (proven 2026-11-05: one bare
# re-configure flipped it), which makes the next run think the cache
# is stale and wipe build-c — a full rebuild on every run. The cache
# already knows the toolchain file on a warm tree; cmake reuses it
# without the flag.
configure_ntg() {
    local args=(-DCMAKE_BUILD_TYPE=Release -DSTATIC_BUILD=OFF -DUSE_LIBCXX=ON -DBINDING=c -DPython_EXECUTABLE="$PYTHON_BIN")
    if ! grep -q "^CMAKE_TOOLCHAIN_FILE:FILEPATH=$NTG_DIR/cmake/Toolchain.cmake\$" build-c/CMakeCache.txt 2>/dev/null; then
        args+=(-DCMAKE_TOOLCHAIN_FILE=cmake/Toolchain.cmake)
    fi
    cmake -S . -B build-c "${args[@]}"
}
if ! configure_ntg; then
    if [ -f "$NTG_DIR/deps/clang/bin/clang" ] && [ ! -x "$NTG_DIR/deps/clang/bin/clang" ]; then
        echo "==> clang was downloaded but is not executable; fixing perms and retrying configure once"
        chmod +x "$NTG_DIR/deps/clang/bin/"*
        configure_ntg
    else
        exit 1
    fi
fi
echo "==> build (incremental; ~4 min first time after libpulse-dev install)"
cmake --build build-c --target ntgcalls -j2

SO="shared-output/lib/libntgcalls.so"
[ -f "$SO" ] || { echo "ERROR: expected $SO missing after build" >&2; exit 1; }
echo "==> verify: $SO ($(stat -c%s "$SO") bytes)"
# Do NOT use `nm | grep -q` here: the script runs under `set -o
# pipefail`, nm -D emits ~820 KB, and grep -q exits on the first
# match while nm still has hundreds of KB to write — nm dies with
# SIGPIPE (141), pipefail propagates it, and the check fails even
# though the symbol IS exported (proven 2026-11-05: 20/20 fails
# under pipefail, 0/20 without). grep -c reads the whole stream, so
# nm always finishes cleanly.
[ "$(nm -D "$SO" | grep -c " T ntg_opus_set_config")" -gt 0 ] || { echo "ERROR: ntg_opus_set_config not exported" >&2; exit 1; }
[ "$(nm -D "$SO" | grep -c " T ntg_opus_get_config")" -gt 0 ] || { echo "ERROR: ntg_opus_get_config not exported" >&2; exit 1; }
[ "$(nm -D "$SO" | grep -c " T ntg_opus_set_bitrate")" -gt 0 ] || { echo "ERROR: ntg_opus_set_bitrate not exported" >&2; exit 1; }
nm -D "$SO" | grep "ntg_opus"
# Runtime copy in lib/: start.sh puts $ROOT/lib FIRST on
# LD_LIBRARY_PATH, which outranks the backend binary's RUNPATH (the
# refs/ntgcalls dir). A stale STOCK 3.0.5 copy in lib/ therefore
# shadows the patched build and crashes the backend at the first
# ntg_opus_* call with "undefined symbol: ntg_opus_set_config"
# (2026-11-05). Keep the runtime copy in sync with the build.
if [ -d "$ROOT/lib" ] && [ -f "$ROOT/lib/libntgcalls.so" ] && ! cmp -s "$NTG_DIR/$SO" "$ROOT/lib/libntgcalls.so"; then
    echo "==> syncing patched .so to $ROOT/lib/libntgcalls.so (a stale copy there would shadow the build)"
    cp --remove-destination "$NTG_DIR/$SO" "$ROOT/lib/libntgcalls.so"
fi
echo "OK: patched libntgcalls.so rebuilt at $NTG_DIR/$SO"
echo "NOTE: if the size changed, update the NTG size pin in scripts/package-release.sh"

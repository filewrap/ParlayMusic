#!/usr/bin/env bash
# Parlay — build the unified stack's compiled components.
# (core-cpp, backend-go, parlay-dsp, Mini App bundle.
# ml-python is not compiled: install.sh creates its venv. Native
# deps TDLib/ntgcalls come from scripts/fetch-deps.sh — run that
# first on a fresh clone; this script fails naming it when the
# libraries are absent.)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

say() { printf '==> %s\n' "$*"; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

mkdir -p "$ROOT/bin" "$ROOT/lib"

# --- 1. Toolchain detection --------------------------------------------------
GO_BIN="${PARLAY_GO_BIN:-$ROOT/.tools/go/bin/go}"
[ -x "$GO_BIN" ] || GO_BIN="/usr/local/go/bin/go"
[ -x "$GO_BIN" ] || GO_BIN="$(command -v go || true)"
[ -n "$GO_BIN" ] || fail "no Go toolchain found"

CARGO_BIN="${PARLAY_CARGO_BIN:-$ROOT/.cargo/bin/cargo}"
[ -x "$CARGO_BIN" ] || CARGO_BIN="$HOME/.cargo/bin/cargo"
[ -x "$CARGO_BIN" ] || CARGO_BIN="$(command -v cargo || true)"
[ -n "$CARGO_BIN" ] || fail "no Cargo toolchain found"

command -v cmake >/dev/null 2>&1 || fail "cmake not found"

# --- 2. Rust DSP engine (services/parlay-dsp -> lib/libparlay_dsp.so) ---------
if [ -d "$ROOT/services/parlay-dsp" ]; then
    say "Building Rust DSP engine (services/parlay-dsp)…"
    ( cd "$ROOT/services/parlay-dsp" && "$CARGO_BIN" build --release )
    DSP_SO="$ROOT/services/parlay-dsp/target/release/libparlay_dsp.so"
    [ -f "$DSP_SO" ] || fail "Rust build failed: $DSP_SO missing"
    cp --remove-destination "$DSP_SO" "$ROOT/lib/libparlay_dsp.so"
fi

# --- 3. Go backend (services/backend-go -> bin/parlay-backend) ----------------
if [ -d "$ROOT/services/backend-go" ]; then
    say "Building Go backend (services/backend-go)…"
    # -tags parlaydsp links libparlay_dsp.so for high-res DSP pipeline
    ( cd "$ROOT/services/backend-go" && CGO_ENABLED=1 "$GO_BIN" build -tags parlaydsp -trimpath -o "$ROOT/bin/parlay-backend" ./cmd/backend )
    [ -x "$ROOT/bin/parlay-backend" ] || fail "Go build failed: bin/parlay-backend missing"
fi

# --- 4. C++ core (services/core-cpp -> bin/parlay-core) ----------------------
if [ -d "$ROOT/services/core-cpp" ]; then
    say "Building C++ core (services/core-cpp)…"
    TDJSON_LIB="$ROOT/lib/libtdjson.so.1.8.72"
    if [ ! -f "$TDJSON_LIB" ] && [ -f "$ROOT/phase4/tdlib-src/build/libtdjson.so.1.8.72" ]; then
        TDJSON_LIB="$ROOT/phase4/tdlib-src/build/libtdjson.so.1.8.72"
    fi
    [ -f "$TDJSON_LIB" ] || fail "libtdjson not found (lib/ or phase4/tdlib-src/build/) — run ./scripts/fetch-deps.sh first (pinned TDLib 1.8.72 + ntgcalls)"
    if [ ! -f "$ROOT/services/core-cpp/build/CMakeCache.txt" ]; then
        cmake -B "$ROOT/services/core-cpp/build" -DCMAKE_BUILD_TYPE=Release -S "$ROOT/services/core-cpp" \
              -DTDJSON_LIB="$TDJSON_LIB"
    fi
    cmake --build "$ROOT/services/core-cpp/build" -j"$(nproc)"
    CORE_BIN="$ROOT/services/core-cpp/build/parlay-core"
    [ -x "$CORE_BIN" ] || fail "C++ build failed: $CORE_BIN missing"
    cp --remove-destination "$CORE_BIN" "$ROOT/bin/parlay-core"
fi

# --- 5. React Mini App bundle -------------------------------------------------
if [ -f "$ROOT/services/miniapp/package.json" ]; then
    command -v node >/dev/null 2>&1 || fail "Node 22+ is required for the Mini App bundle"
    NODE_MAJOR="$(node -p 'process.versions.node.split(".")[0]')"
    [ "$NODE_MAJOR" -ge 22 ] || fail "Node 22+ is required for the Mini App bundle"
    say "Building Mini App bundle (services/miniapp)…"
    ( cd "$ROOT/services/miniapp" && ./build.sh ) || fail "Mini App build failed"
    say "Mini App bundle built."
fi

say "Compiled services built. Run ./install.sh to configure the optional Python services."

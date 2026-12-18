#!/usr/bin/env bash
# Compiler-only C++ regression gates; no Telegram binaries or credentials.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../services/core-cpp"
out="$(mktemp -d)"
trap 'rm -rf -- "$out"' EXIT
cxx=("${CXX:-g++}" -std=c++20 -pthread -I src)
"${cxx[@]}" tests/stream_stats_card_test.cpp src/json.cpp -o "$out/stream_stats"
"$out/stream_stats"
"${cxx[@]}" tests/config_test.cpp src/{config,toml}.cpp -o "$out/config"
"$out/config" ../../parlay.toml.example
"${cxx[@]}" tests/store_test.cpp src/{store,json}.cpp -o "$out/store"
"$out/store"
"${cxx[@]}" tests/core_policy_test.cpp src/{core_api,json}.cpp -o "$out/policy"
"$out/policy"
"${cxx[@]}" tests/ui_test.cpp src/{scram,json,config,toml}.cpp -o "$out/ui"
"$out/ui"
"${cxx[@]}" tests/ipc_lifecycle_test.cpp src/{ipc,config,toml,json}.cpp -o "$out/ipc"
timeout 15s "$out/ipc" "$out/fixture.sock"

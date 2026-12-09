#!/usr/bin/env bash
# Parlay Mini App — React 2D liquid-glass player + lazy 3D room
# scene (step 4). Builds the static bundle into dist/, which the
# Go backend serves (backend http_addr, [backend] miniapp_dir;
# Docker image builds it in the miniapp stage).
#
# Usage:
#   services/miniapp/build.sh   # install (once) + typecheck + build
#   npm test                    # vitest (api/timeline ports)
set -euo pipefail
cd "$(dirname "$0")"

if [ ! -x node_modules/.bin/vite ]; then
  echo "miniapp: installing dependencies..." >&2
  npm install --no-audit --no-fund >&2
fi

npm run build
echo "miniapp: built dist/ ($(ls dist/ | tr '\n' ' '))"

# backend-go image. Multi-stage:
#   ntgcalls  pinned ntgcalls 3.0.5 + Opus patch, fetched and built
#             by scripts/fetch-deps.sh (refs/ is gitignored; a fresh
#             clone has no prebuilt shared-output to copy — that
#             COPY was the fresh-clone break). Stock upstream zips
#             are NOT usable: they lack the ntg_opus_* C API.
#   dsp       parlay-dsp (Rust) built with cargo --locked; the old
#             image required a prebuilt libparlay_dsp.so in the
#             checkout (target/ is gitignored — same fresh-clone
#             break, now fixed here).
#   miniapp   React Mini App (services/miniapp) built with npm ci;
#             dist/ is copied into the runtime image and served by
#             the backend (PARLAY_MINIAPP_DIR=/app/miniapp/dist).
#   build     Go 1.26 + cgo against both libraries above.
#   runtime   slim Debian + ffmpeg + the yt-dlp daemon venv.
#
# Build context is the REPO ROOT (see docker-compose.yml): the cgo
# link bakes ${SRCDIR}/../../../../refs/ntgcalls/shared-output/lib
# as its rpath, so refs/ must sit at <context>/refs in the build
# stage. At runtime both .so files are copied to /app/lib and
# LD_LIBRARY_PATH points there, so the image works even though the
# baked rpaths are build-time paths. The backend finds the yt-dlp
# venv + worker script by walking up from its working directory
# (/app): both are copied under /app/scripts.
#
# Proxy build args (http_proxy etc.) are honoured by apt/curl/cargo/
# go in every stage; docker-compose.yml passes them through from the
# host environment. Values are build-time only, never ENV.

FROM gcc:13-bookworm AS ntgcalls
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
# X11 family: ntgcalls/WebRTC desktop-capture headers (step 8 —
# the bare-metal VPS build died on these one at a time; the image
# installs the same set scripts/fetch-deps.sh checks for).
RUN apt-get update && apt-get install -y --no-install-recommends \
    make curl ca-certificates patch python3 python3-pip libasound2-dev libpulse-dev \
    libx11-dev libxext-dev libxfixes-dev libxdamage-dev libxrandr-dev libxcomposite-dev libxcursor-dev libxi-dev libxtst-dev \
    && rm -rf /var/lib/apt/lists/*
# ntgcalls 3.0.5 requires CMake >= 3.27; bookworm ships 3.25, so the
# fresh-clone build died at configure (step 9 E2E). Pin a pip CMake
# in this stage only — the runtime image stays bookworm/glibc-matched.
RUN pip install --no-cache-dir --break-system-packages 'cmake==3.31.6' \
    && cmake --version | head -1
WORKDIR /src
COPY scripts/fetch-deps.sh scripts/rebuild-ntgcalls.sh ./scripts/
COPY patches/ntgcalls-opus-encoder ./patches/ntgcalls-opus-encoder
RUN ./scripts/fetch-deps.sh ntgcalls

FROM rust:1-bookworm AS dsp
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
# libopus0: parlay-dsp links the runtime filename libopus.so.0
# directly (hand-rolled FFI, no headers needed) — the file must
# exist at link time.
RUN apt-get update && apt-get install -y --no-install-recommends libopus0 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY services/parlay-dsp ./services/parlay-dsp
RUN cd services/parlay-dsp && cargo build --release --locked

FROM node:24-bookworm-slim AS miniapp
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
WORKDIR /src/services/miniapp
COPY services/miniapp/package.json services/miniapp/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY services/miniapp ./
RUN npm run build

FROM golang:1.26-bookworm AS build
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
WORKDIR /src
# internal/voice cgo links -lz (ntgcalls); golang:bookworm has no
# zlib headers, so the fresh-clone link died "cannot find -lz"
# (step 9 E2E). Runtime stage carries zlib1g explicitly too.
RUN apt-get update && apt-get install -y --no-install-recommends zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*
COPY services/backend-go/go.mod services/backend-go/go.sum ./services/backend-go/
RUN cd services/backend-go && go mod download
COPY services/backend-go ./services/backend-go
COPY --from=ntgcalls /src/refs/ntgcalls/shared-output ./refs/ntgcalls/shared-output
# Phase 5: the DSP engine. The cgo binding (#include "parlay_dsp.h"
# + -L services/parlay-dsp/target/release) needs the header AND the
# .so, now built in the dsp stage above instead of prebuilt.
COPY services/parlay-dsp/parlay_dsp.h ./services/parlay-dsp/
COPY --from=dsp /src/services/parlay-dsp/target/release/libparlay_dsp.so ./services/parlay-dsp/target/release/
RUN cd services/backend-go \
    && CGO_ENABLED=1 go build -tags parlaydsp -trimpath -o /out/parlay-backend ./cmd/backend

FROM debian:bookworm-slim
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
RUN apt-get update && apt-get install -y --no-install-recommends \
    python3 python3-venv ffmpeg libopus0 zlib1g ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/parlay-backend /usr/local/bin/parlay-backend
COPY --from=build /src/refs/ntgcalls/shared-output/lib/libntgcalls.so /app/lib/libntgcalls.so
# Phase 5: the DSP engine. libopus0 above is explicit (not just
# transitive via ffmpeg): libparlay_dsp.so links libopus.so.0
# directly (hand-rolled FFI — symphonia 0.5 has no Opus codec).
COPY --from=build /src/services/parlay-dsp/target/release/libparlay_dsp.so /app/lib/libparlay_dsp.so
COPY scripts/yt_dlp_worker.py /app/scripts/yt_dlp_worker.py
COPY --from=miniapp /src/services/miniapp/dist /app/miniapp/dist
RUN python3 -m venv /app/scripts/yt-dlp-venv \
    && /app/scripts/yt-dlp-venv/bin/pip install -q 'yt-dlp==2026.12.06'
ENV PARLAY_DATA_DIR=/data
ENV PARLAY_MINIAPP_DIR=/app/miniapp/dist
ENV LD_LIBRARY_PATH=/app/lib
HEALTHCHECK --interval=5s --timeout=5s --retries=12 --start-period=10s \
  CMD test -S /data/parlay-backend.sock || exit 1
CMD ["parlay-backend"]

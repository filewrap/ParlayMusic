# core-cpp image. Multi-stage: g++ 13 + CMake build, slim runtime.
# libtdjson.so is linked at BUILD TIME (Phase 2): the build stage
# fetches + builds pinned TDLib 1.8.69 via scripts/fetch-deps.sh
# (checksum-verified source; phase4/ is gitignored, so a fresh clone
# has no prebuilt .so to copy — that COPY was the fresh-clone break)
# into phase4/tdlib-src/build/libtdjson.so.1.8.69, the path the
# CMakeLists defaults to. The runtime stage carries it in
# /usr/local/lib — the binary's RUNPATH covers $ORIGIN/../lib, and
# the binary lives in /usr/local/bin. There is no dlopen of
# libtdjson anywhere: the binary cannot start without the .so.
# Runtime needs: curl CLI (healthcheck), ffmpeg (Opus pipeline
# + dispatcher), libssl3/zlib1g (libtdjson's own link deps). No
# Python: the voice bridge (voice_bridge.py, Telethon child) was
# DELETED in Phase 5 — ntgcalls is a native library linked
# in-process by the Go backend, and the assistant session lives in
# TD_SESSION_DIR via TDLib.
#
# Build context is the REPO ROOT (see docker-compose.yml).
FROM gcc:13-bookworm AS build
# Proxy support (Phase 7 A6): lets image builds run behind an HTTP(S)
# proxy (apt/curl/cmake all honour these env vars). No-op when no
# build args are passed. Values are build-time only, never ENV.
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
RUN apt-get update && apt-get install -y --no-install-recommends \
    cmake curl ca-certificates gperf libssl-dev zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
# Pinned TDLib first (slow, cacheable layer): only the fetch script
# and the vendored schema it verifies against.
COPY scripts/fetch-deps.sh ./scripts/fetch-deps.sh
COPY contracts/td_api.tl ./contracts/td_api.tl
RUN ./scripts/fetch-deps.sh tdlib
COPY services/core-cpp ./services/core-cpp
RUN cmake -S services/core-cpp -B services/core-cpp/build -DCMAKE_BUILD_TYPE=Release \
    && cmake --build services/core-cpp/build --parallel 2
# --parallel 2, not unbounded: every test target recompiles the
# dispatcher/rich TUs, and 4 parallel -O3 cc1plus on the 8 GB VPS
# filled RAM+swap and thrashed (step 9 E2E fresh-clone build).

FROM debian:bookworm-slim
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
RUN apt-get update && apt-get install -y --no-install-recommends \
    curl ffmpeg ca-certificates libssl3 zlib1g \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /src/services/core-cpp/build/parlay-core /usr/local/bin/parlay-core
COPY --from=build /src/phase4/tdlib-src/build/libtdjson.so.1.8.69 /usr/local/lib/libtdjson.so.1.8.69
# gcc:13 build needs GLIBCXX_3.4.32; bookworm runtime libstdc++
# stops at 3.4.30, so the core died at exec (step 9 E2E). Carry
# the build stage's libstdc++ in /usr/local/lib (binary RUNPATH
# covers $ORIGIN/../lib).
COPY --from=build /usr/local/lib64/libstdc++.so.6.0.32 /usr/local/lib/libstdc++.so.6.0.32
RUN ln -sf libstdc++.so.6.0.32 /usr/local/lib/libstdc++.so.6 && ldconfig
ENV PORT=8080
ENV PARLAY_DATA_DIR=/data
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=5s --retries=5 --start-period=10s \
  CMD curl -fsS http://localhost:8080/healthz || exit 1
CMD ["parlay-core"]

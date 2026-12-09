# ml-python image (unification step 6): NeuroSync + Gate as the
# third process. Build context is the REPO ROOT (docker-compose.yml).
# No Telegram token, no TCP port: UDS socket in the shared data
# volume (/data/parlay-ml.sock), backend-go is the sole client.
# ffmpeg is a real runtime need (audio/fetch.py clip decode).
FROM python:3.12.7-slim-bookworm
ARG http_proxy
ARG https_proxy
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG no_proxy
ARG NO_PROXY
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app/services/ml-python
COPY services/ml-python/requirements.txt ./requirements.txt
RUN pip install --no-cache-dir -r requirements.txt
COPY services/ml-python ./
# compass/ (step 5) rides this same image and runs in-process in
# main.py — one ml-python process hosts both rankers.
ENV PARLAY_DATA_DIR=/data
ENV PYTHONUNBUFFERED=1
HEALTHCHECK --interval=10s --timeout=5s --retries=6 --start-period=15s \
  CMD test -S /data/parlay-ml.sock || exit 1
CMD ["python", "main.py"]

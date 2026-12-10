# syntax=docker/dockerfile:1.7
# Hardened rootless OCI image for the Goby Clean-Room homogeneous server (RFC v1.2).
# Includes FFmpeg 7.x + Mesa VA-API / Vulkan (libplacebo) runtime, resident
# goby-gpu-helper warm GPU compute pool, and TLS CA roots for built-in online
# metadata scrapers (TMDB) and local GPU/CPU transcoding.

FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/goby ./cmd/goby
COPY internal/kernel ./internal/kernel
COPY internal/platform ./internal/platform
COPY internal/core ./internal/core
COPY internal/mediaplane ./internal/mediaplane
COPY internal/api ./internal/api
COPY internal/compat ./internal/compat
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/goby ./cmd/goby

FROM debian:trixie-slim AS helper-builder
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      rustc \
      cargo \
      bindgen \
      clang \
      pkg-config \
      libavformat-dev \
      libavcodec-dev \
      libavfilter-dev \
      libavutil-dev \
      libswresample-dev \
    && rm -rf /var/lib/apt/lists/*
COPY cmd/goby-gpu-helper ./cmd/goby-gpu-helper
RUN mkdir -p /out \
    && cd cmd/goby-gpu-helper \
    && cargo build --release --locked \
    && cp target/release/goby-gpu-helper /out/goby-gpu-helper

FROM debian:trixie-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      ffmpeg \
      libva2 \
      libva-drm2 \
      libvulkan1 \
      mesa-va-drivers \
      mesa-vulkan-drivers \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 goby && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin goby \
    && mkdir -p /var/lib/goby/blobs /var/cache/goby/segcache /media \
    && install -d -o 10001 -g 10001 /var/cache/goby-gpu \
    && chown -R 10001:10001 /var/lib/goby /var/cache/goby
COPY --from=builder /out/goby /usr/local/bin/goby
COPY --from=helper-builder /out/goby-gpu-helper /usr/local/bin/goby-gpu-helper
ENV XDG_CACHE_HOME=/tmp
USER 10001:10001
EXPOSE 8096 32400
ENTRYPOINT ["/usr/local/bin/goby"]

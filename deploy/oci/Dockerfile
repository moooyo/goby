# syntax=docker/dockerfile:1.7
# Hardened rootless OCI image for the Goby homogeneous server (RFC v2.0).
# Multi-target runtime:
#   - runtime-slim (default `runtime`): lean image without Mesa/LLVM GPU drivers (~300 MB smaller),
#     ideal for Direct Play/Remux, remote goby-worker pools, or NVIDIA container runtime.
#   - runtime-gpu: adds Mesa VA-API / Vulkan (libplacebo) drivers (+ optional ENABLE_INTEL_QSV=1)
#     for local AMD/Intel hardware transcoding and 4K HDR tone-mapping.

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
COPY cmd/goby-search ./cmd/goby-search
RUN mkdir -p /out \
    && (cd cmd/goby-gpu-helper \
        && cargo build --release --locked \
        && cp target/release/goby-gpu-helper /out/goby-gpu-helper) \
    && (cd cmd/goby-search \
        && cargo build --release --locked \
        && cp target/release/goby-search /out/goby-search)

FROM debian:trixie-slim AS runtime-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      libavformat61 \
      libavcodec61 \
      libavfilter10 \
      libavutil59 \
      libswresample5 \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/* \
    && groupadd -g 10001 goby && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin goby \
    && mkdir -p /var/lib/goby/blobs /var/lib/goby/search-index /var/cache/goby/segcache /media \
    && install -d -o 10001 -g 10001 /var/cache/goby-gpu \
    && chown -R 10001:10001 /var/lib/goby /var/cache/goby
COPY --from=builder /out/goby /usr/local/bin/goby
COPY --from=helper-builder /out/goby-gpu-helper /usr/local/bin/goby-gpu-helper
COPY --from=helper-builder /out/goby-search /usr/local/bin/goby-search
ENV XDG_CACHE_HOME=/tmp
USER 10001:10001
EXPOSE 8096
ENTRYPOINT ["/usr/local/bin/goby"]

FROM runtime-slim AS runtime-gpu
ARG ENABLE_INTEL_QSV=0
USER 0:0
RUN apt-get update && apt-get install -y --no-install-recommends \
      libva2 \
      libva-drm2 \
      libvulkan1 \
      mesa-va-drivers \
      mesa-vulkan-drivers \
    && if [ "$ENABLE_INTEL_QSV" = "1" ]; then \
         apt-get install -y --no-install-recommends intel-media-va-driver libvpl2; \
         if apt-cache show libmfx-gen1.2 >/dev/null 2>&1; then \
           apt-get install -y --no-install-recommends libmfx-gen1.2; \
         fi; \
       fi \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/*
USER 10001:10001

FROM runtime-slim AS runtime

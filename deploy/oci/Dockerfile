# syntax=docker/dockerfile:1.7
# Hardened rootless multi-arch (amd64 + arm64) OCI image for the Goby homogeneous server (RFC v3.0).
# Bundles embedded web/player (/) and web/admin (/admin/) SPAs via -tags embed_ui.
# Multi-target runtime:
#   - runtime-slim (default `runtime`): lean image without Mesa/LLVM GPU drivers (~300 MB smaller),
#     including `libvulkan1` (~150 KB loader) so NVIDIA container runtime
#     (`NVIDIA_DRIVER_CAPABILITIES=compute,video,utility,graphics`) can load the host Vulkan ICD
#     for `libplacebo` HDR/DoVi tone-mapping without installing Mesa/AMD drivers. Ideal for
#     Direct Play/Remux, remote goby-worker pools, or NVIDIA hosts.
#   - runtime-gpu: adds Mesa VA-API / Vulkan (`libplacebo`) drivers for local AMD/Intel hardware
#     transcoding and 4K HDR tone-mapping. Pass `--build-arg ENABLE_INTEL_QSV=1` on amd64 to
#     install `intel-media-va-driver`, `libvpl2`, and `libmfx-gen1.2` for Intel Quick Sync / Arc.

FROM --platform=$BUILDPLATFORM node:22-alpine AS ui-player-builder
WORKDIR /app
COPY web/shared ./shared
COPY web/player/package.json web/player/package-lock.json ./player/
WORKDIR /app/player
RUN npm ci --no-audit --no-fund
COPY web/player ./
RUN GOMAXPROCS=2 npm run build

FROM --platform=$BUILDPLATFORM node:22-alpine AS ui-admin-builder
WORKDIR /app
COPY web/shared ./shared
COPY web/admin/package.json web/admin/package-lock.json ./admin/
WORKDIR /app/admin
RUN npm ci --no-audit --no-fund
COPY web/admin ./
RUN GOMAXPROCS=2 npx tsc --noEmit && GOMAXPROCS=2 npx vite build --base=/admin/

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS builder
ARG TARGETOS=linux
ARG TARGETARCH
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
COPY internal/webui ./internal/webui
COPY --from=ui-player-builder /app/player/dist ./internal/webui/dist/player
COPY --from=ui-admin-builder /app/admin/dist ./internal/webui/dist/admin
RUN CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-$(go env GOARCH)}" \
    go build -tags embed_ui -trimpath -ldflags="-s -w" -o /out/goby ./cmd/goby

FROM debian:trixie-slim AS helper-builder
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      rustc \
      cargo \
      bindgen \
      clang \
      g++ \
      pkg-config \
      libavformat-dev \
      libavcodec-dev \
      libavfilter-dev \
      libavutil-dev \
      libswresample-dev \
      libplacebo-dev \
      libvulkan-dev \
      libdrm-dev \
      libva-dev \
      libass-dev \
      libharfbuzz-dev \
      libwoff-dev \
    && rm -rf /var/lib/apt/lists/*
COPY cmd/goby-gpu-helper ./cmd/goby-gpu-helper
COPY cmd/goby-search ./cmd/goby-search
RUN mkdir -p /out \
    && (cd cmd/goby-gpu-helper \
        && cargo build --release --locked --bin goby-gpu-helper --bin goby-cpu-helper --bin goby-font-helper \
        && cp target/release/goby-gpu-helper /out/goby-gpu-helper \
        && cp target/release/goby-cpu-helper /out/goby-cpu-helper \
        && cp target/release/goby-font-helper /out/goby-font-helper) \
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
      libplacebo349 \
      libass9 \
      libvulkan1 \
      libharfbuzz-subset0 \
      libwoff1 \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/* \
    && groupadd -g 10001 goby && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin goby \
    && mkdir -p /var/lib/goby/blobs /var/lib/goby/search-index /var/cache/goby/segcache /media \
    && install -d -o 10001 -g 10001 /var/cache/goby-gpu \
    && chown -R 10001:10001 /var/lib/goby /var/cache/goby
COPY --from=builder /out/goby /usr/local/bin/goby
COPY --from=helper-builder /out/goby-gpu-helper /usr/local/bin/goby-gpu-helper
COPY --from=helper-builder /out/goby-cpu-helper /usr/local/bin/goby-cpu-helper
COPY --from=helper-builder /out/goby-font-helper /usr/local/bin/goby-font-helper
COPY --from=helper-builder /out/goby-search /usr/local/bin/goby-search
ENV XDG_CACHE_HOME=/tmp
USER 10001:10001
EXPOSE 8096
ENTRYPOINT ["/usr/local/bin/goby"]

FROM runtime-slim AS runtime-gpu
ARG TARGETARCH
ARG ENABLE_INTEL_QSV=0
USER 0:0
RUN apt-get update && apt-get install -y --no-install-recommends \
      libva2 \
      libva-drm2 \
      libvulkan1 \
      mesa-va-drivers \
      mesa-vulkan-drivers \
    && if [ "$ENABLE_INTEL_QSV" = "1" ] && [ "${TARGETARCH:-amd64}" = "amd64" ]; then \
         apt-get install -y --no-install-recommends intel-media-va-driver libvpl2; \
         if apt-cache show libmfx-gen1.2 >/dev/null 2>&1; then \
           apt-get install -y --no-install-recommends libmfx-gen1.2; \
         fi; \
       fi \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/*
USER 10001:10001

FROM runtime-slim AS runtime

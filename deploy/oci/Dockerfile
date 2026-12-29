# syntax=docker/dockerfile:1.7
# Hardened rootless multi-arch (amd64 + arm64) OCI image for the single-instance Goby server.
# Bundles embedded web/player (/) and web/admin (/admin/) SPAs via -tags embed_ui,
# alongside goby-video-worker (GPU video CMAF) and goby-cpu-worker (CPU audio/media/font jobs).
# Catalog search runs in-process with zero external search daemon.
# Multi-target runtime:
#   - runtime-slim (default `runtime`): lean image without Mesa/LLVM GPU drivers (~300 MB smaller),
#     including `libvulkan1` (~150 KB loader) so NVIDIA container runtime
#     (`NVIDIA_DRIVER_CAPABILITIES=compute,video,utility,graphics`) can load the host Vulkan ICD
#     for `libplacebo` HDR/DoVi tone-mapping without installing Mesa/AMD drivers.
#   - runtime-gpu: adds Mesa VA-API / Vulkan (`libplacebo`) drivers for local AMD/Intel hardware
#     transcoding and 4K HDR tone-mapping. Pass `--build-arg ENABLE_INTEL_QSV=1` on amd64 to
#     install `intel-media-va-driver`, `libvpl2`, and the OneVPL GPU runtime (`libmfx-gen1.2` or
#     `intel-vpl-gpu-rt`) for Intel Quick Sync / Arc.

FROM --platform=$BUILDPLATFORM node:22-alpine AS ui-builder
WORKDIR /app
COPY web/package.json web/package-lock.json ./
COPY web/shared/package.json ./shared/
COPY web/player/package.json ./player/
COPY web/admin/package.json ./admin/
RUN --mount=type=cache,id=goby-npm-cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY web/tsconfig.json web/vite.config.ts ./
COPY web/shared ./shared
COPY web/player ./player
COPY web/admin ./admin
RUN GOMAXPROCS=2 npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,id=goby-go-mod,target=/go/pkg/mod \
    go mod download
COPY cmd/goby ./cmd/goby
COPY internal/kernel ./internal/kernel
COPY internal/platform ./internal/platform
COPY internal/core ./internal/core
COPY internal/mediaplane ./internal/mediaplane
COPY internal/api ./internal/api
COPY internal/compat ./internal/compat
COPY internal/webui ./internal/webui
COPY --from=ui-builder /app/dist ./internal/webui/dist
RUN --mount=type=cache,id=goby-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=goby-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-$(go env GOARCH)}" \
    go build -tags embed_ui -trimpath -ldflags="-s -w" -o /out/goby ./cmd/goby

FROM debian:trixie-slim AS helper-builder
ARG TARGETARCH
WORKDIR /src
ENV CARGO_HOME=/root/.cargo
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
      libavutil-dev \
      libswresample-dev \
      libswscale-dev \
      libplacebo-dev \
      libvulkan-dev \
      libdrm-dev \
      libva-dev \
      libass-dev \
      libharfbuzz-dev \
      libwoff-dev \
    && rm -rf /var/lib/apt/lists/*
COPY cmd/goby-media-worker ./cmd/goby-media-worker
RUN --mount=type=cache,id=goby-cargo-registry,target=/root/.cargo/registry \
    --mount=type=cache,id=goby-cargo-git,target=/root/.cargo/git \
    --mount=type=cache,id=goby-cargo-target-${TARGETARCH:-amd64},target=/src/cmd/goby-media-worker/target \
    set -eu \
    && mkdir -p /out \
    && (cd cmd/goby-media-worker \
        && GOBY_REQUIRE_ALL_NATIVE_DEPS=1 cargo build --release --locked --bins \
        && cp target/release/goby-video-worker /out/goby-video-worker \
        && cp target/release/goby-cpu-worker /out/goby-cpu-worker) \
    && video_ldd="$(ldd /out/goby-video-worker)" \
    && cpu_ldd="$(ldd /out/goby-cpu-worker)" \
    && if printf '%s\n%s\n' "$video_ldd" "$cpu_ldd" | grep -q "not found"; then \
         echo "ERROR: missing shared library in built Rust workers" >&2; \
         printf '=== goby-video-worker ===\n%s\n=== goby-cpu-worker ===\n%s\n' "$video_ldd" "$cpu_ldd" >&2; \
         exit 1; \
       fi \
    && printf '%s\n' "$video_ldd" | grep -q 'libass\.so' \
    && printf '%s\n' "$video_ldd" | grep -q 'libva\.so' \
    && printf '%s\n' "$cpu_ldd" | grep -q 'libharfbuzz-subset\.so' \
    && printf '%s\n' "$cpu_ldd" | grep -q 'libwoff2enc\.so'

FROM debian:trixie-slim AS runtime-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      libavformat61 \
      libavcodec61 \
      libavutil59 \
      libswresample5 \
      libswscale8 \
      libplacebo349 \
      libass9 \
      libvulkan1 \
      libharfbuzz-subset0 \
      libwoff1 \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/* \
    && groupadd -g 10001 goby && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin goby \
    && mkdir -p /var/cache/goby/blobs /var/cache/goby/segcache /var/cache/goby/gpu/nv /var/cache/goby/gpu/gl /var/lib/goby/artwork /media \
    && chown -R 10001:10001 /var/cache/goby /var/lib/goby/artwork \
    && install -d -m 0700 -o 10001 -g 10001 /var/lib/goby/state
COPY --from=builder /out/goby /usr/local/bin/goby
COPY --from=helper-builder /out/goby-video-worker /usr/local/bin/goby-video-worker
COPY --from=helper-builder /out/goby-cpu-worker /usr/local/bin/goby-cpu-worker
ENV XDG_CACHE_HOME=/tmp
USER 10001:10001
EXPOSE 8096
HEALTHCHECK --interval=10s --timeout=5s --start-period=10s --retries=6 \
  CMD ["/usr/local/bin/goby", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/goby"]

FROM runtime-slim AS runtime-gpu
ARG TARGETARCH
ARG ENABLE_INTEL_QSV=0
USER 0:0
RUN set -eu \
    && apt-get update && apt-get install -y --no-install-recommends \
      mesa-va-drivers \
      mesa-vulkan-drivers \
    && if [ "$ENABLE_INTEL_QSV" = "1" ] && [ "${TARGETARCH:-amd64}" = "amd64" ]; then \
         apt-get install -y --no-install-recommends intel-media-va-driver libvpl2 \
         && if apt-cache show libmfx-gen1.2 >/dev/null 2>&1; then \
              apt-get install -y --no-install-recommends libmfx-gen1.2; \
            elif apt-cache show intel-vpl-gpu-rt >/dev/null 2>&1; then \
              apt-get install -y --no-install-recommends intel-vpl-gpu-rt; \
            else \
              echo "ERROR: ENABLE_INTEL_QSV=1 requested, but neither libmfx-gen1.2 nor intel-vpl-gpu-rt is available in apt" >&2; \
              exit 1; \
            fi; \
       fi \
    && rm -rf /var/lib/apt/lists/* /usr/share/doc/* /usr/share/man/* /usr/share/info/* /usr/share/locale/*
USER 10001:10001

FROM runtime-slim AS runtime

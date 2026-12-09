# syntax=docker/dockerfile:1.7
# Hardened rootless OCI image for the Goby Clean-Room homogeneous server (RFC v1.2).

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

FROM debian:bookworm-slim AS runtime
RUN groupadd -g 10001 goby && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin goby \
    && mkdir -p /var/lib/goby/blobs /media \
    && chown -R 10001:10001 /var/lib/goby
COPY --from=builder /out/goby /usr/local/bin/goby
USER 10001:10001
EXPOSE 8096 32400
ENTRYPOINT ["/usr/local/bin/goby"]

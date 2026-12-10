# Goby

Goby is a high-performance, protocol-neutral Linux media server written in Go (with a memory-safe Rust resident GPU helper) backed by PostgreSQL 17 and FFmpeg, featuring first-class Emby playback compatibility, pluggable Plex local protocol support, pure-Go CMAF/fMP4 and MPEG-TS media kernels, and standalone React frontends (`web/player` and `web/admin`).

## Architecture

- [Clean-Room Architecture Specification (RFC v1.3)](docs/architecture/clean-room-architecture-rfc.md)
- [Clean-Room PostgreSQL 17 & FFmpeg Scale Benchmarks](docs/benchmarks/clean-room-scale-benchmark.md)
- [Native API v1 & MediaPlane v1 OpenAPI](docs/api/v1-openapi.yaml)
- [Admin API v1 OpenAPI](docs/api/admin-v1-openapi.yaml)

## Deployment

All backend and frontend services ship as independent, hardened rootless OCI images:

- [OCI deployment guide](deploy/oci/README.md)
- [Homogeneous single-node / HA Compose stack](deploy/oci/compose.homogeneous-ha.yaml)

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

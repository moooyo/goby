# Goby

Goby is a Linux media server with an Emby-compatible API, implemented in Go with
PostgreSQL and FFmpeg, an embedded React administrator dashboard (`web/admin`),
and an optional standalone React + Vite consumer player (`web/player`).

## Deployment

Goby's official delivery form is a Docker image running on Docker Engine with an
external PostgreSQL 17 database.

- [Docker quick start](deploy/oci/QUICKSTART.md)
- [Linux amd64 software OCI guide](deploy/oci/README.md)
- [Linux amd64 AMD GPU OCI guide](deploy/oci/README.amd.md)
- [Standalone player OCI guide](deploy/oci/README.player.md)
- [Online providers in Docker](deploy/oci/README.providers.md)
- [Current release catalog](deploy/oci/current-release.json)

## Verification

Run architectural and build checks on Linux (`test-env`):

```bash
./scripts/verify-arch.sh
go test ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

# Operational Guardrails

- **Remote verification (`test-env`)**: Reuse shared Go caches (`/root/.cache/go-build`, `/root/go/pkg/mod`). If isolating `GOCACHE`, create it empty and reclaim private caches/scratch after worker exit; keep compiler scratch separate from media fixtures.
- **Temporary test instances**: Stop and remove all temporary Goby/Emby containers, data/cache/transcode dirs, images, lock files, and proxy/firewall rules once testing finishes.
- **No NAS access in tests**: Never read, list, stat, mount, run `du`/`df` on, or copy from NAS mounts (`/srv/goby/nas` or any CIFS/NFS/SMB path) during testing, benchmarking, verification, or debugging unless explicitly pre-approved. Use local synthetic fixtures and local disk checks (`df -h /`).

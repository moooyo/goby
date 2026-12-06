# Remote verification capacity

Before preparing a new verification environment on `test-env`, read
`docs/development/test-env-capacity-policy.md`.

Reuse shared Go build and module caches for ordinary runs. Respect an explicitly
selected isolated environment; create its private build cache empty and budget
it rather than copying caches into every task or source variant.

During authorized task closeout, reclaim inactive private compiler caches and
scratch after the workers have exited. Retain source, data and raw evidence
separately, and preserve the selected filesystem for media test fixtures.

# Temporary test instances

Whenever a temporary Goby test instance or stock Emby test instance is started
(for verification, comparison, or debugging on `docker-gpu`, `test-env`, or any
other host), stop and clean it up completely once testing finishes. Remove its
containers, Compose entries, temporary data/cache/transcode directories,
temporary images, lock files, and temporary firewall or reverse-proxy rules so
no orphaned test deployment remains behind.

# NAS mount prohibition during testing

Never access NAS mounts (such as `/srv/goby/nas` or any CIFS, NFS, or SMB
NAS-backed path) during testing, benchmarking, verification, or debugging
unless explicitly approved by the user in advance.

This prohibition covers mounting NAS paths into temporary test containers as
well as reading, listing, statting, running `du`/`df` on NAS paths, or copying
test fixtures from NAS storage. Keep all test media, temporary databases,
caches, and scratch strictly on local host storage (for example, locally
generated synthetic fixtures on local `ext4`), and scope disk checks to local
mount points (such as `df -h /`).

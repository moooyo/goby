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

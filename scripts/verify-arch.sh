#!/usr/bin/env bash
set -euo pipefail

# Executable architectural, dependency, migration, and safety lint suite.
# Run on Linux (test-env / CI) using shared Go build/module caches.
go test -mod=readonly -v ./internal/archlint ./internal/kernel/helperwire
go vet -mod=readonly ./cmd/... ./internal/...
go vet -mod=readonly -tags e2e ./tests/e2e
if [[ -d internal/webui/dist ]]; then
  go vet -mod=readonly -tags embed_ui ./internal/webui
fi
go test -mod=readonly -tags e2e -c -o /dev/null ./tests/e2e

# Compile-check standalone //go:build ignore Go scripts so they never silently rot.
script_tmp="$(mktemp -d "${TMPDIR:-/tmp}/goby-verify-scripts-XXXXXX")"
trap 'rm -rf -- "$script_tmp"' EXIT
for script in scripts/*.go; do
  [[ -f "$script" ]] || continue
  go build -mod=readonly -o "${script_tmp}/$(basename "$script" .go)" "$script"
done

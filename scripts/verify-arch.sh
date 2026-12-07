#!/usr/bin/env bash
set -euo pipefail

# Executable architectural, dependency, migration, and safety lint suite.
# Run on Linux (test-env / CI) using shared Go build/module caches.
go test -mod=readonly -v ./internal/archlint
go vet -mod=readonly ./cmd/... ./internal/...

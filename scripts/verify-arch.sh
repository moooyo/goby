#!/usr/bin/env bash
set -euo pipefail

# Executable architectural, dependency, migration, and safety lint suite.
# Run on Linux (test-env) using shared Go build/module caches.
go test -v ./internal/archlint
go vet ./cmd/... ./internal/...

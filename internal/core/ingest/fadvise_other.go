//go:build !(linux && (amd64 || arm64 || riscv64 || loong64 || ppc64le || s390x))

package ingest

import "io"

func hintRandomAccessReader(_ io.ReaderAt) {}

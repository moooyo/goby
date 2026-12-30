//go:build !(linux && (amd64 || arm64 || riscv64 || loong64 || ppc64le || s390x))

package mediaplane

import "os"

func hintFileAccess(_ *os.File, _ fileAccessAdvice) {}

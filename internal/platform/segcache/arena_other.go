//go:build !linux

package segcache

import (
	"io"
	"os"
)

func arenaSupportsManagedZeroCopy() bool {
	return false
}

func createArenaOSFile() (*os.File, error) {
	return createUnlinkedTempArena()
}

func punchArenaHole(_ *os.File, _, _ int64) error {
	return nil
}

func sendfileArenaRange(_ io.Writer, _ *os.File, _, _ int64) (int64, bool, error) {
	return 0, false, nil
}

func copyFileRangeAt(dst *os.File, dstOff int64, src *os.File, srcOff, length int64) error {
	return preadPwriteCopyRangeAt(dst, dstOff, src, srcOff, length)
}

//go:build !linux

package segcache

import "os"

func createArenaOSFile() (*os.File, error) {
	return createUnlinkedTempArena()
}

func openIndependentArenaFD(_ *os.File) (*os.File, bool) {
	return nil, false
}

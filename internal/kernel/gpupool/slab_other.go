//go:build !linux

package gpupool

import "os"

func createSlabOSFile() (*os.File, error) {
	return createUnlinkedTempSlab()
}

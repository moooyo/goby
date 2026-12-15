package blob

import (
	"fmt"
	"os"
	"path/filepath"
)

// StoreConfig configures the local NVMe blob directory store.
type StoreConfig struct {
	BlobDir string
}

// BuildStore constructs the local NVMe blob store.
func BuildStore(cfg StoreConfig) (Store, error) {
	blobDir := cfg.BlobDir
	if blobDir == "" {
		blobDir = filepath.Join(os.TempDir(), "goby-blobs")
	}
	store, err := NewLocalCAS(blobDir)
	if err != nil {
		return nil, fmt.Errorf("init local blob store: %w", err)
	}
	return store, nil
}

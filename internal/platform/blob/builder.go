package blob

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5/pgxpool"
)

// StoreConfig configures the local disposable NVMe derivative blob directory store.
type StoreConfig struct {
	BlobDir string
}

// BuildStore constructs the local disposable NVMe derivative blob store.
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

// BuildStores constructs split blob persistence behind the unified Store
// interface:
//   - When pool != nil: custom stores irreplaceable curated assets in
//     PostgreSQL custom_blobs, derived stores rebuildable derivatives in the
//     local disposable NVMe directory, and reader serves both via LayeredStore.
//   - When pool == nil: all three return the single local store.
func BuildStores(cfg StoreConfig, pool *pgxpool.Pool) (custom Store, derived Store, reader Store, err error) {
	derived, err = BuildStore(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	if pool == nil {
		return derived, derived, derived, nil
	}
	custom = NewPGCustomBlobStore(pool)
	reader = NewLayeredStore(custom, derived)
	return custom, derived, reader, nil
}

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

// BuildStores constructs explicit split blob persistence:
//   - When pool != nil: custom stores irreplaceable curated assets (artwork and
//     user-uploaded subtitles) in PostgreSQL custom_blobs, and derived stores
//     rebuildable derivatives (extracted subtitles, embedded fonts, PGS streams,
//     and trickplay.bif) in the local disposable NVMe directory.
//   - When pool == nil: both return the single local store.
func BuildStores(cfg StoreConfig, pool *pgxpool.Pool) (custom Store, derived Store, err error) {
	derived, err = BuildStore(cfg)
	if err != nil {
		return nil, nil, err
	}
	if pool == nil {
		return derived, derived, nil
	}
	custom = NewPGCustomBlobStore(pool)
	return custom, derived, nil
}

package blob

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// StoreConfig separates rebuildable blob storage from optional artwork originals.
type StoreConfig struct {
	BlobDir    string
	ArtworkDir string
}

// ResolveNodeStores is the node's single blob composition point. ArtworkDir
// opts into storing imported artwork originals outside PostgreSQL.
func ResolveNodeStores(cfg StoreConfig, pool *pgxpool.Pool, custom, derived Store) (Store, Store, Store, error) {
	if pool != nil {
		dir := cfg.BlobDir
		if dir == "" {
			dir = filepath.Join(os.TempDir(), "goby-blobs")
		}
		if derived == nil {
			local, err := NewLocalCAS(dir)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("init derivative store: %w", err)
			}
			derived = local
		}
		if custom == nil {
			cached, err := NewDiskReadThroughCache(NewPGCustomBlobStore(pool), filepath.Join(dir, "custom-cache"), DefaultCustomBlobCacheMaxBytes)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("init custom blob read-through cache: %w", err)
			}
			custom = cached
		}
	}
	if derived == nil {
		derived = NewMemoryStore()
	}
	if custom == nil {
		custom = derived
	}
	var artwork Store
	if dir := strings.TrimSpace(cfg.ArtworkDir); dir != "" {
		local, err := NewLocalCAS(dir)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("init imported artwork store: %w", err)
		}
		artwork = local
	}
	return custom, derived, artwork, nil
}

package blob

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DerivativeCache stores rebuildable local NVMe derivatives (media sample
// indexes, extracted subtitles, thumbnails/BIF, resized artwork) keyed by
// (asset_id, media_revision, kind) under a simple mtime/LRU disk budget.
// Deleting this directory is always safe and non-destructive.
type DerivativeCache struct {
	root     string
	maxBytes int64
}

// NewDerivativeCache initializes a rebuildable local derivative cache rooted at root.
func NewDerivativeCache(root string, maxBytes int64) (*DerivativeCache, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("blob: empty derivative cache root")
	}
	cleanRoot := filepath.Clean(root)
	if err := os.MkdirAll(cleanRoot, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create derivative cache root: %w", err)
	}
	return &DerivativeCache{root: cleanRoot, maxBytes: maxBytes}, nil
}

// Path returns the deterministic local file path for (assetID, mediaRevision, kind, name).
func (d *DerivativeCache) Path(assetID int64, mediaRevision int32, kind, name string) string {
	safeKind := filepath.Base(strings.TrimSpace(kind))
	safeName := filepath.Base(strings.TrimSpace(name))
	if safeKind == "." || safeKind == "/" || safeKind == "" {
		safeKind = "misc"
	}
	if safeName == "." || safeName == "/" || safeName == "" {
		safeName = "data"
	}
	return filepath.Join(d.root, fmt.Sprintf("%d", assetID), fmt.Sprintf("r%d", mediaRevision), safeKind, safeName)
}

// Put atomically writes data to the derivative path for (assetID, mediaRevision, kind, name).
func (d *DerivativeCache) Put(assetID int64, mediaRevision int32, kind, name string, data []byte) (string, error) {
	dst := d.Path(assetID, mediaRevision, kind, name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".deriv-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return dst, nil
}

// Get reads the cached derivative bytes and touches mtime for LRU ordering.
func (d *DerivativeCache) Get(assetID int64, mediaRevision int32, kind, name string) ([]byte, error) {
	dst := d.Path(assetID, mediaRevision, kind, name)
	data, err := os.ReadFile(dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	now := time.Now()
	_ = os.Chtimes(dst, now, now)
	return data, nil
}

// DeleteAsset removes all cached derivatives for assetID.
func (d *DerivativeCache) DeleteAsset(assetID int64) error {
	return os.RemoveAll(filepath.Join(d.root, fmt.Sprintf("%d", assetID)))
}

// PruneToBudget evicts oldest-mtime files until total disk usage is <= maxBytes.
func (d *DerivativeCache) PruneToBudget() (removed int, freedBytes int64, err error) {
	if d == nil || d.maxBytes <= 0 {
		return 0, 0, nil
	}
	type fileEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	var (
		entries []fileEntry
		total   int64
	)
	err = filepath.WalkDir(d.root, func(path string, de fs.DirEntry, walkErr error) error {
		if walkErr != nil || de.IsDir() {
			return nil
		}
		fi, infoErr := de.Info()
		if infoErr != nil || !fi.Mode().IsRegular() {
			return nil
		}
		entries = append(entries, fileEntry{path: path, size: fi.Size(), modTime: fi.ModTime()})
		total += fi.Size()
		return nil
	})
	if err != nil || total <= d.maxBytes {
		return 0, 0, err
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].modTime.Before(entries[j].modTime)
	})
	for _, e := range entries {
		if total <= d.maxBytes {
			break
		}
		if rmErr := os.Remove(e.path); rmErr == nil {
			total -= e.size
			freedBytes += e.size
			removed++
		}
	}
	return removed, freedBytes, nil
}

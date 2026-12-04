package server

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	imageDiskCacheMagic     = "GOBYIMG1\n"
	imageDiskCacheSuffix    = ".gobyimg"
	imageDiskCacheMaxBytes  = int64(512 << 20)
	imageDiskCacheMaxFiles  = 16384
	imageDiskCachePruneStep = 64
)

// imageDiskCache persists rendered image variants on local storage so thumbnail
// grids survive restarts and memory-LRU evictions without re-reading media roots.
type imageDiskCache struct {
	dir     string
	writes  atomic.Uint64
	pruning atomic.Bool
	mu      sync.Mutex
}

func newImageDiskCache(dir string) *imageDiskCache {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" || dir == "." || dir == string(filepath.Separator) {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent == filepath.Clean(os.TempDir()) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil
	}
	probeName := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probeName)
	return &imageDiskCache{dir: dir}
}

func (c *imageDiskCache) entryPath(key, keyHash string) (subdir, full string) {
	name := keyHash
	if name == "" {
		name = imageVariantDigest(key)
	}
	subdir = filepath.Join(c.dir, name[:2])
	return subdir, filepath.Join(subdir, name+imageDiskCacheSuffix)
}

func (c *imageDiskCache) get(key string) (cachedImage, bool) {
	return c.getWithHash(key, "")
}

func (c *imageDiskCache) getWithHash(key, keyHash string) (cachedImage, bool) {
	if c == nil {
		return cachedImage{}, false
	}
	_, path := c.entryPath(key, keyHash)
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(raw, []byte(imageDiskCacheMagic)) {
		return cachedImage{}, false
	}
	rest := raw[len(imageDiskCacheMagic):]
	ctEnd := bytes.IndexByte(rest, '\n')
	if ctEnd <= 0 || ctEnd > 64 {
		return cachedImage{}, false
	}
	contentType := string(rest[:ctEnd])
	rest = rest[ctEnd+1:]
	etagEnd := bytes.IndexByte(rest, '\n')
	if etagEnd <= 0 || etagEnd > 128 {
		return cachedImage{}, false
	}
	etag := string(rest[:etagEnd])
	body := rest[etagEnd+1:]
	if len(body) == 0 || len(body) > imageCacheMaxEntryBytes {
		return cachedImage{}, false
	}
	data := make([]byte, len(body))
	copy(data, body)
	return cachedImage{key: key, keyHash: keyHash, contentType: contentType, etag: etag, data: data}, true
}

func (c *imageDiskCache) put(value cachedImage) {
	if c == nil || len(value.data) == 0 || len(value.data) > imageCacheMaxEntryBytes || value.contentType == "" || value.etag == "" {
		return
	}
	if strings.ContainsAny(value.contentType, "\r\n") || strings.ContainsAny(value.etag, "\r\n") {
		return
	}
	subdir, path := c.entryPath(value.key, value.keyHash)
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(subdir, ".tmp-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	var header bytes.Buffer
	header.WriteString(imageDiskCacheMagic)
	header.WriteString(value.contentType)
	header.WriteByte('\n')
	header.WriteString(value.etag)
	header.WriteByte('\n')
	_, err = tmp.Write(header.Bytes())
	if err == nil {
		_, err = tmp.Write(value.data)
	}
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if c.writes.Add(1)%imageDiskCachePruneStep == 0 && c.pruning.CompareAndSwap(false, true) {
		go func() {
			defer c.pruning.Store(false)
			c.prune()
		}()
	}
}

func (c *imageDiskCache) prune() {
	c.mu.Lock()
	defer c.mu.Unlock()
	type fileEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	var entries []fileEntry
	var totalBytes int64
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), imageDiskCacheSuffix) {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		totalBytes += info.Size()
		entries = append(entries, fileEntry{path: path, size: info.Size(), modTime: info.ModTime()})
		return nil
	})
	if totalBytes <= imageDiskCacheMaxBytes && len(entries) <= imageDiskCacheMaxFiles {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].modTime.Before(entries[j].modTime)
	})
	targetBytes := imageDiskCacheMaxBytes * 3 / 4
	targetFiles := imageDiskCacheMaxFiles * 3 / 4
	remaining := len(entries)
	for _, entry := range entries {
		if totalBytes <= targetBytes && remaining <= targetFiles {
			break
		}
		if os.Remove(entry.path) == nil {
			totalBytes -= entry.size
			remaining--
		}
	}
}

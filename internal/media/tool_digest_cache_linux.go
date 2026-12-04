package media

import (
	"context"
	"os"
	"sync"
	"syscall"
	"time"
)

type toolDigestCacheKey struct {
	dev       uint64
	ino       uint64
	mode      uint32
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	ctimeSec  int64
	ctimeNsec int64
}

const (
	toolDigestCacheMaxEntries = 64
	toolDigestCacheMinAge     = 2 * time.Second
)

var (
	toolDigestCacheMu sync.Mutex
	toolDigestCache   = make(map[toolDigestCacheKey]string)
)

func toolDigestKey(info os.FileInfo) (toolDigestCacheKey, bool) {
	if info == nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return toolDigestCacheKey{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return toolDigestCacheKey{}, false
	}
	now := time.Now()
	mtime := time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec))
	ctime := time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec))
	// Skip caching files created or modified within the filesystem timestamp
	// granularity window so rapid in-place updates cannot alias a cached digest.
	if now.Sub(mtime) < toolDigestCacheMinAge || now.Sub(ctime) < toolDigestCacheMinAge {
		return toolDigestCacheKey{}, false
	}
	return toolDigestCacheKey{
		dev:       uint64(stat.Dev),
		ino:       uint64(stat.Ino),
		mode:      uint32(stat.Mode),
		size:      info.Size(),
		mtimeSec:  int64(stat.Mtim.Sec),
		mtimeNsec: int64(stat.Mtim.Nsec),
		ctimeSec:  int64(stat.Ctim.Sec),
		ctimeNsec: int64(stat.Ctim.Nsec),
	}, true
}

// SettledFileSHA256 returns the SHA-256 hex digest of an opened regular
// executable or model file, reusing an in-process cache keyed by immutable
// stat identity for settled files. Callers still verify descriptor invariance
// after returning.
func SettledFileSHA256(ctx context.Context, file *os.File, before os.FileInfo) (string, error) {
	return cachedToolFileDigest(ctx, file, before)
}

func cachedToolFileDigest(ctx context.Context, file *os.File, before os.FileInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, cacheable := toolDigestKey(before)
	if cacheable {
		toolDigestCacheMu.Lock()
		digest, ok := toolDigestCache[key]
		toolDigestCacheMu.Unlock()
		if ok {
			return digest, nil
		}
	}
	digest, err := mediaEditFileDigest(ctx, file, before.Size())
	if err != nil {
		return "", err
	}
	if cacheable && subtitleFileUnchanged(file, before) {
		toolDigestCacheMu.Lock()
		if len(toolDigestCache) >= toolDigestCacheMaxEntries {
			clear(toolDigestCache)
		}
		toolDigestCache[key] = digest
		toolDigestCacheMu.Unlock()
	}
	return digest, nil
}

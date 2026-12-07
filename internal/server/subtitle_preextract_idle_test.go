//go:build linux

package server

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/subtitlecache"
)

func TestSubtitlePreextractorPersistsFailuresAcrossRestarts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub-cache")
	disk, err := subtitlecache.OpenDiskCache(dir, 16<<20, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	key := strings.Repeat("a", 64)
	p1 := &subtitlePreextractor{
		failedPath: filepath.Join(disk.Dir(), preextractFailedFilename),
		failed:     make(map[string]time.Time),
	}
	p1.recordFailure(key)
	if !p1.isFailedBackedOff(key) {
		t.Fatal("recorded failure was not backed off in memory")
	}

	p2 := &subtitlePreextractor{
		failedPath: filepath.Join(disk.Dir(), preextractFailedFilename),
		failed:     make(map[string]time.Time),
	}
	p2.loadPersistedFailures()
	if !p2.isFailedBackedOff(key) {
		t.Fatal("persisted failure did not survive restart")
	}
}

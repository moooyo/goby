package library

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultLocalWatchDebounce   = 2500 * time.Millisecond
	MinLocalWatchDebounce       = 100 * time.Millisecond
	MaxLocalWatchDebounce       = 30 * time.Second
	DefaultLocalWatchMaxWatches = 4096
	MinLocalWatchMaxWatches     = 1
	MaxLocalWatchMaxWatches     = 65536
)

// LocalDirectoryWatcherOptions configures the optional local filesystem
// watcher that triggers debounced targeted scans for local library roots.
type LocalDirectoryWatcherOptions struct {
	Debounce   time.Duration
	MaxWatches int
}

// WithLocalDirectoryWatcher enables the optional local directory watcher on
// platforms that support kernel directory notifications (Linux inotify).
// Network mounts are skipped automatically; watch exhaustion or queue overflow
// degrades safely to a full library scan.
func WithLocalDirectoryWatcher(options LocalDirectoryWatcherOptions) Option {
	return func(settings *storeOptions) error {
		if options.Debounce == 0 {
			options.Debounce = DefaultLocalWatchDebounce
		}
		if options.Debounce < MinLocalWatchDebounce || options.Debounce > MaxLocalWatchDebounce {
			return fmt.Errorf("%w: local watcher debounce must be between %s and %s", ErrInvalidInput, MinLocalWatchDebounce, MaxLocalWatchDebounce)
		}
		if options.MaxWatches == 0 {
			options.MaxWatches = DefaultLocalWatchMaxWatches
		}
		if options.MaxWatches < MinLocalWatchMaxWatches || options.MaxWatches > MaxLocalWatchMaxWatches {
			return fmt.Errorf("%w: local watcher max watches must be between %d and %d", ErrInvalidInput, MinLocalWatchMaxWatches, MaxLocalWatchMaxWatches)
		}
		copied := options
		settings.localWatcher = &copied
		return nil
	}
}

func watcherIgnoredFilename(name string) bool {
	if name == "" {
		return false
	}
	if ignoredName(name) {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".crdownload") || strings.HasSuffix(lower, ".swp") || strings.HasSuffix(lower, ".swx")
}

// watcherManagedSidecarSubdir matches Goby-owned artifact subdirectories under
// backdrops/ so background clip, waveform, and subtitle-timeline writes never
// trigger self-feedback directory rescans while user theme videos in backdrops/
// remain observed.
func watcherManagedSidecarSubdir(parentDir, name string) bool {
	if name == "" || !strings.EqualFold(filepath.Base(parentDir), "backdrops") {
		return false
	}
	return name == "goby" || name == "goby-waveforms" || name == "goby-subtitle-timelines"
}

func (s *Store) notifyWatcherRefresh() {
	if s == nil || s.localWatcher == nil {
		return
	}
	s.localWatcher.requestRefresh()
}

func (s *Store) dispatchWatchedLibraryScan(libraryID string, dirtyDirs []string, roots []libraryRoot, fullFallback bool) error {
	if s == nil || s.closing.Load() || s.ctx.Err() != nil {
		return context.Canceled
	}
	var options ScanOptions
	if !fullFallback && len(dirtyDirs) > 0 {
		merged, err := mergeScanTargetPaths(nil, dirtyDirs, roots)
		if err != nil || len(merged) == 0 {
			// Fall back to a full scan if root topology shifted before dispatch.
			options = ScanOptions{}
		} else {
			options.Paths = merged
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	_, err := s.StartScanWithOptions(ctx, libraryID, options)
	return err
}

func watchedDirWithinRoot(dir, rootPath string) bool {
	_, ok := pathInsideRoot(filepath.Clean(dir), filepath.Clean(rootPath))
	return ok
}

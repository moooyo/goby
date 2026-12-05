package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// MetadataDir configures the optional local directory where Goby stores
// detached metadata and derived media artifacts (artwork mirrors, background
// clips, audio waveforms, subtitle timelines, and downloaded subtitles) so
// mounted media roots can remain read-only and spun down during browsing.
func loadMetadataDir() (string, error) {
	dir := os.Getenv("GOBY_METADATA_DIR")
	if dir == "" {
		return "", nil
	}
	if !recoveryDirectory(dir) || strings.TrimSpace(dir) != dir {
		return "", fmt.Errorf("GOBY_METADATA_DIR must be a bounded canonical absolute Linux directory other than the filesystem root")
	}
	return dir, nil
}

// ValidateMetadataDir checks a requested detached metadata directory without
// creating or opening any path on disk. An empty value disables detached
// metadata storage.
func ValidateMetadataDir(value string, excludedRoots []string) error {
	if value == "" {
		return nil
	}
	if !recoveryDirectory(value) || strings.TrimSpace(value) != value {
		return fmt.Errorf("use a canonical absolute Linux directory other than the filesystem root")
	}
	for _, root := range excludedRoots {
		if root != "" && recoveryDirectoriesOverlap(value, path.Clean(root)) {
			return fmt.Errorf("use a dedicated directory separate from media, caches, scratch, logs, web assets, and recovery stores")
		}
	}
	return nil
}

// MetadataDirExclusions returns all other deployment roots that a managed
// detached metadata directory must not contain or be contained by.
func (c Config) MetadataDirExclusions() []string {
	roots := append([]string{
		c.Transcoding.CacheDirectory,
		c.Timeshift.CacheDirectory,
		c.SubtitleCache.Directory,
		c.MediaAnalysis.CacheDirectory,
		c.MediaOperations.ScratchDirectory,
		c.MediaDiagnostics.ScratchDirectory,
		c.Diagnostics.WithDefaults().Directory,
		c.ScanEvidence.Directory,
		c.WebDirectory,
	}, c.MediaRoots...)
	if c.Recovery != (RecoveryConfig{}) {
		recovery := c.Recovery.WithDefaults()
		roots = append(roots, recovery.Directory, recovery.OperationsDirectory, recovery.Backups.Directory)
	}
	result := make([]string, 0, len(roots))
	seen := make(map[string]bool, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			absolute = root
		}
		absolute = path.Clean(absolute)
		if !seen[absolute] {
			result = append(result, absolute)
			seen[absolute] = true
		}
	}
	return result
}

func (c Config) validateMetadataDir() error {
	if c.MetadataDir == "" {
		return nil
	}
	if !recoveryDirectory(c.MetadataDir) || strings.TrimSpace(c.MetadataDir) != c.MetadataDir {
		return fmt.Errorf("GOBY_METADATA_DIR must be a bounded canonical absolute Linux directory other than the filesystem root")
	}
	for _, peer := range []struct {
		name string
		dir  string
	}{
		{"GOBY_TRANSCODE_CACHE", c.Transcoding.CacheDirectory},
		{"GOBY_TIMESHIFT_CACHE", c.Timeshift.CacheDirectory},
		{"GOBY_SUBTITLE_CACHE_DIR", c.SubtitleCache.Directory},
		{"media analysis cache", c.MediaAnalysis.CacheDirectory},
		{"media operations scratch", c.MediaOperations.ScratchDirectory},
		{"media diagnostics scratch", c.MediaDiagnostics.ScratchDirectory},
		{"diagnostics directory", c.Diagnostics.WithDefaults().Directory},
		{"scan evidence directory", c.ScanEvidence.Directory},
		{"GOBY_RECOVERY_STATE_DIR", c.Recovery.Directory},
		{"GOBY_RECOVERY_OPERATIONS_DIR", c.Recovery.OperationsDirectory},
		{"GOBY_BACKUP_DIR", c.Recovery.Backups.Directory},
		{"GOBY_WEB_DIR", c.WebDirectory},
	} {
		if peer.dir != "" && recoveryDirectoriesOverlap(c.MetadataDir, peer.dir) {
			return fmt.Errorf("GOBY_METADATA_DIR and %s must be separate non-overlapping directories", peer.name)
		}
	}
	for _, root := range c.MediaRoots {
		if root != "" && recoveryDirectoriesOverlap(c.MetadataDir, root) {
			return fmt.Errorf("GOBY_METADATA_DIR must not overlap GOBY_MEDIA_ROOTS")
		}
	}
	return nil
}

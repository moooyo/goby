package config

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// ValidateMetadataDir checks a requested detached metadata directory without
// creating or opening any path on disk. Detached metadata storage is configured
// exclusively via administrator settings; an empty value disables it.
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

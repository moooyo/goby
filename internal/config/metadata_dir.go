package config

import (
	"fmt"
	"os"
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
	if !recoveryDirectory(dir) {
		return "", fmt.Errorf("GOBY_METADATA_DIR must be a bounded canonical absolute Linux directory other than the filesystem root")
	}
	return dir, nil
}

func (c Config) validateMetadataDir() error {
	if c.MetadataDir == "" {
		return nil
	}
	if !recoveryDirectory(c.MetadataDir) {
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

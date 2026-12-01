package config

import (
	"fmt"
	"os"
	"strconv"
)

const (
	DefaultSubtitleCacheMaxBytes int64 = 512 << 20
	MinSubtitleCacheMaxBytes     int64 = 16 << 20
	MaxSubtitleCacheMaxBytes     int64 = 4 << 30
)

// SubtitleCacheConfig controls the optional durable on-disk cache for extracted
// embedded text subtitles and its idle background pre-extractor. An empty
// Directory keeps extraction cache in-memory only.
type SubtitleCacheConfig struct {
	Directory  string
	MaxBytes   int64
	Preextract bool
}

func loadSubtitleCache() (SubtitleCacheConfig, error) {
	dir := os.Getenv("GOBY_SUBTITLE_CACHE_DIR")
	rawMax := os.Getenv("GOBY_SUBTITLE_CACHE_MAX_BYTES")
	rawPre := os.Getenv("GOBY_SUBTITLE_PREEXTRACT_ENABLED")
	if dir == "" && rawMax == "" && rawPre == "" {
		return SubtitleCacheConfig{}, nil
	}
	c := SubtitleCacheConfig{Directory: dir}
	if rawMax != "" {
		parsed, err := strconv.ParseInt(rawMax, 10, 64)
		if err != nil {
			return SubtitleCacheConfig{}, fmt.Errorf("GOBY_SUBTITLE_CACHE_MAX_BYTES must be a decimal integer")
		}
		c.MaxBytes = parsed
	} else if dir != "" {
		c.MaxBytes = DefaultSubtitleCacheMaxBytes
	}
	if rawPre != "" {
		parsed, err := strconv.ParseBool(rawPre)
		if err != nil {
			return SubtitleCacheConfig{}, fmt.Errorf("GOBY_SUBTITLE_PREEXTRACT_ENABLED must be a boolean")
		}
		c.Preextract = parsed
	} else if dir != "" {
		c.Preextract = true
	}
	return c, c.Validate()
}

// ResolvedMaxBytes returns the effective byte budget when the cache is enabled.
func (c SubtitleCacheConfig) ResolvedMaxBytes() int64 {
	if c.MaxBytes > 0 {
		return c.MaxBytes
	}
	return DefaultSubtitleCacheMaxBytes
}

func (c SubtitleCacheConfig) Validate() error {
	if c == (SubtitleCacheConfig{}) {
		return nil
	}
	if c.Directory == "" && c.Preextract {
		return fmt.Errorf("GOBY_SUBTITLE_PREEXTRACT_ENABLED requires GOBY_SUBTITLE_CACHE_DIR")
	}
	if c.Directory != "" && !recoveryDirectory(c.Directory) {
		return fmt.Errorf("GOBY_SUBTITLE_CACHE_DIR must be a bounded canonical absolute Linux directory other than the filesystem root")
	}
	if c.MaxBytes != 0 && (c.MaxBytes < MinSubtitleCacheMaxBytes || c.MaxBytes > MaxSubtitleCacheMaxBytes) {
		return fmt.Errorf("GOBY_SUBTITLE_CACHE_MAX_BYTES must be between %d and %d", MinSubtitleCacheMaxBytes, MaxSubtitleCacheMaxBytes)
	}
	return nil
}

func (c Config) validateSubtitleCache() error {
	if err := c.SubtitleCache.Validate(); err != nil {
		return err
	}
	if c.SubtitleCache.Directory == "" {
		return nil
	}
	for _, peer := range []struct {
		name string
		dir  string
	}{
		{"GOBY_TRANSCODE_CACHE", c.Transcoding.CacheDirectory},
		{"GOBY_TIMESHIFT_CACHE", c.Timeshift.CacheDirectory},
		{"media analysis cache", c.MediaAnalysis.CacheDirectory},
		{"GOBY_RECOVERY_STATE_DIR", c.Recovery.Directory},
		{"GOBY_RECOVERY_OPERATIONS_DIR", c.Recovery.OperationsDirectory},
		{"GOBY_BACKUP_DIR", c.Recovery.Backups.Directory},
	} {
		if peer.dir != "" && recoveryDirectoriesOverlap(c.SubtitleCache.Directory, peer.dir) {
			return fmt.Errorf("GOBY_SUBTITLE_CACHE_DIR and %s must be separate non-overlapping directories", peer.name)
		}
	}
	return nil
}

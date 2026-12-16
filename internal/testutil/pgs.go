package testutil

import (
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/testutil/mediafmt"
)

// ErrInvalidPGS is returned when a buffer does not contain valid Blu-ray PGS
// (.sup) framing.
var ErrInvalidPGS = mediafmt.ErrInvalidPGS

// BuildPGSWindowManifest scans a raw Blu-ray PGS (.sup) stream and partitions
// it into deterministic time windows where every window's byte range begins at
// an Epoch Start or Acquisition Point display set.
func BuildPGSWindowManifest(sup []byte, windowMS int64) (subtitle.PGSWindowManifest, error) {
	return mediafmt.BuildPGSWindowManifest(sup, windowMS)
}

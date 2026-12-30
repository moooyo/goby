package media

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/moooyo/goby/internal/kernel/probe"
)

const (
	timelineBucketCount = 1024
	maxTimelineBytes    = 3 << 20
)

// MediaAnalysisWrite carries all revision-fenced outputs of a single
// RunMediaAnalysis pass so PGMediaStore can commit BIF, chapters/auto-markers,
// and timeline analysis in one single PostgreSQL transaction and row UPDATE.
type MediaAnalysisWrite struct {
	BIFBlobKey      string
	Chapters        []probe.ChapterFacts
	Markers         []DetectedMarker
	TimelineBlobKey string
}

type coalescedAnalysisStore interface {
	StoreMediaAnalysisResults(ctx context.Context, assetID int64, revision int32, write MediaAnalysisWrite) (updated bool, itemIDs []int64, err error)
}

type timelineAnalysisStore interface {
	AssetAnalysisCurrent(ctx context.Context, assetID int64, revision int32) (bool, error)
	StoreTimelineAnalysis(ctx context.Context, assetID int64, revision int32, key string) (bool, error)
	StoreAnalysisBIF(ctx context.Context, assetID int64, revision int32, key string) (bool, error)
	ReplaceAnalysisChapters(ctx context.Context, assetID int64, revision int32, chapters []probe.ChapterFacts) error
	StoreAnalysisMarkers(ctx context.Context, assetID int64, revision int32, markers []DetectedMarker) error
}

type timelineAnalysis struct {
	DurationMS int64            `json:"duration_ms"`
	Audio      []audioWaveform  `json:"audio"`
	Bitmap     []bitmapTimeline `json:"bitmap"`
}

type audioWaveform struct {
	StreamIndex int        `json:"stream_index"`
	Buckets     [][]uint16 `json:"buckets"`
}

type bitmapTimeline struct {
	StreamIndex int       `json:"stream_index"`
	Intervals   [][]int64 `json:"intervals"`
}

func validTimelineAnalysis(raw []byte, asset AssetMeta) bool {
	var analysis timelineAnalysis
	if json.Unmarshal(raw, &analysis) != nil || analysis.DurationMS != asset.DurationMS ||
		analysis.Audio == nil || len(analysis.Audio) > 8 || analysis.Bitmap == nil || len(analysis.Bitmap) > 16 {
		return false
	}
	indices := make(map[int]bool, len(analysis.Audio)+len(analysis.Bitmap))
	for _, audio := range analysis.Audio {
		if indices[audio.StreamIndex] || len(audio.Buckets) != timelineBucketCount || !audioStreamExists(asset, audio.StreamIndex) {
			return false
		}
		indices[audio.StreamIndex] = true
		measured := false
		for _, levels := range audio.Buckets {
			if levels == nil {
				continue
			}
			if len(levels) != 2 || levels[1] > levels[0] {
				return false
			}
			measured = true
		}
		if !measured {
			return false
		}
	}
	for _, bitmap := range analysis.Bitmap {
		if indices[bitmap.StreamIndex] || bitmap.Intervals == nil || len(bitmap.Intervals) > 8000 || !bitmapStreamExists(asset, bitmap.StreamIndex) {
			return false
		}
		indices[bitmap.StreamIndex] = true
		lastEnd := int64(-1)
		for _, interval := range bitmap.Intervals {
			if len(interval) != 2 || interval[0] < 0 || interval[0] <= lastEnd || interval[0] >= interval[1] || interval[1] > asset.DurationMS {
				return false
			}
			lastEnd = interval[1]
		}
	}
	return true
}

func audioStreamExists(asset AssetMeta, index int) bool {
	for _, stream := range asset.AudioTracks {
		if stream.Index == index {
			return true
		}
	}
	return false
}

func bitmapStreamExists(asset AssetMeta, index int) bool {
	for _, stream := range asset.Subtitles {
		if stream.Index != index || stream.IsExternal {
			continue
		}
		switch stream.Codec {
		case "pgs", "hdmv_pgs_subtitle", "pgssub", "vobsub", "dvdsub", "dvd_subtitle":
			return true
		}
	}
	return false
}

// storeInlineTimelineAnalysis validates and persists a timeline artifact produced
// directly during the single-pass analyze_video job, avoiding a second full-file read.
func (a *Analyzer) storeInlineTimelineAnalysis(ctx context.Context, store timelineAnalysisStore, asset AssetMeta, raw []byte) (bool, error) {
	if len(raw) == 0 || len(raw) > maxTimelineBytes || !validTimelineAnalysis(raw, asset) {
		return false, nil
	}
	key, _, err := a.blobs.Put(ctx, bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	return store.StoreTimelineAnalysis(ctx, asset.AssetID, asset.MediaRevision, key)
}

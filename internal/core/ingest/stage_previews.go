package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	stagePreviewVideoMaxBytes int64 = 32 << 20
	stagePreviewAudioMaxBytes int64 = 12 << 20

	// StagePreviewSourceCurated marks operator-provided clips from .goby-previews/.
	StagePreviewSourceCurated = "curated"
	// StagePreviewSourceGenerated marks background auto-generated hover preview clips.
	StagePreviewSourceGenerated = "generated"
)

// DiscoveredStagePreview describes one curated preview clip found beneath
// .goby-previews/<itemId>/ during a library walk.
type DiscoveredStagePreview struct {
	ItemID   int64
	Slug     string
	RelPath  string
	Size     int64
	MtimeNS  int64
	ETag     string
	MaxBytes int64
}

// StagePreviewRecord mirrors catalog.StagePreviewRecord persisted in
// catalog_items.stage_previews JSONB.
type StagePreviewRecord struct {
	Slug          string `json:"slug"`
	BlobKey       string `json:"blob_key"`
	Size          int64  `json:"size"`
	Source        string `json:"source,omitempty"`
	MediaRevision int32  `json:"media_revision,omitempty"`
	MtimeNS       int64  `json:"mtime_ns,omitempty"`
	ETag          string `json:"etag,omitempty"`
}

// IsGenerated reports whether r was produced by background preview generation
// rather than an operator-curated .goby-previews/ file.
func (r StagePreviewRecord) IsGenerated() bool {
	return r.Source == StagePreviewSourceGenerated
}

// StagePreviewStore reads and updates scan-indexed stage preview records on
// catalog_items without coupling handlers to raw SQL.
type StagePreviewStore interface {
	ListLibraryStagePreviews(ctx context.Context, libraryID int64) (map[int64][]StagePreviewRecord, error)
	UpdateItemStagePreviews(ctx context.Context, libraryID, itemID int64, previews []StagePreviewRecord) (bool, error)
}

var _ StagePreviewStore = (*PGRepository)(nil)

// ParseStagePreviewPath parses a clean relative path under .goby-previews/<itemId>/<filename>
// into its catalog item ID, canonical preview slug, and byte size limit.
func ParseStagePreviewPath(cleanRel string) (itemID int64, slug string, maxBytes int64, ok bool) {
	rest, found := strings.CutPrefix(cleanRel, storage.StagePreviewDir+"/")
	if !found {
		return 0, "", 0, false
	}
	rawID, filename, found := strings.Cut(rest, "/")
	if !found || rawID == "" || filename == "" || strings.ContainsRune(filename, '/') {
		return 0, "", 0, false
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", 0, false
	}
	switch strings.ToLower(filename) {
	case "theme.mp4":
		return id, "theme-video", stagePreviewVideoMaxBytes, true
	case "theme.mp3":
		return id, "theme-audio", stagePreviewAudioMaxBytes, true
	case "background.mp4":
		return id, "background", stagePreviewVideoMaxBytes, true
	case "trailer.mp4":
		return id, "trailer", stagePreviewVideoMaxBytes, true
	default:
		return 0, "", 0, false
	}
}

// ListLibraryStagePreviews returns all non-empty stage_previews arrays currently
// persisted for active items in libraryID.
func (r *PGRepository) ListLibraryStagePreviews(ctx context.Context, libraryID int64) (map[int64][]StagePreviewRecord, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if libraryID <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, stage_previews
		FROM catalog_items
		WHERE library_id = $1
		  AND deleted_at IS NULL
		  AND stage_previews <> '[]'::jsonb`,
		libraryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[int64][]StagePreviewRecord)
	for rows.Next() {
		var (
			itemID int64
			raw    []byte
		)
		if err := rows.Scan(&itemID, &raw); err != nil {
			return nil, err
		}
		var recs []StagePreviewRecord
		if len(raw) > 2 {
			if err := json.Unmarshal(raw, &recs); err == nil && len(recs) > 0 {
				out[itemID] = recs
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateItemStagePreviews persists previews onto catalog_items.stage_previews
// for a visible movie, series, or episode in libraryID.
func (r *PGRepository) UpdateItemStagePreviews(ctx context.Context, libraryID, itemID int64, previews []StagePreviewRecord) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("ingest: nil pg pool")
	}
	if libraryID <= 0 || itemID <= 0 {
		return false, nil
	}
	if previews == nil {
		previews = []StagePreviewRecord{}
	}
	encoded, err := json.Marshal(previews)
	if err != nil {
		return false, err
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE catalog_items
		SET stage_previews = $3::jsonb,
		    updated_at     = now()
		WHERE id = $1
		  AND library_id = $2
		  AND deleted_at IS NULL
		  AND kind IN ('movie', 'series', 'episode', 'other')`,
		itemID, libraryID, string(encoded),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

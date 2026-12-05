package library

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

const (
	maxActiveSubtitles     = 32
	maxSubtitleIdentities  = 4096
	maxSubtitleStreamIndex = 1<<31 - 1
)

// Subtitle is an indexed, validated external caption track. Its index shares
// the media stream namespace. Sidecar snapshots and owned bytes are persisted
// separately from the primary media probe.
type Subtitle struct {
	Index                                           int
	Codec, Language, Title, MIMEType, Tag, Filename string
	IsDefault, IsForced, IsHearingImpaired          bool
	Size                                            int64
	ModifiedAt                                      time.Time
	// Owned tracks are database-backed derivatives without a sidecar pathname.
	Owned bool `json:"-"`
	// Detached tracks are stored in local GOBY_METADATA_DIR instead of beside media.
	Detached bool `json:"-"`
}

// SubtitleContent contains a validated source, before output conversion.
type SubtitleContent struct {
	Data []byte
	Info Subtitle
	// ModifiedAt includes filesystem change time for conditional HTTP responses.
	ModifiedAt time.Time
}

type storedSubtitle struct {
	Subtitle
	relativePath, identity, rootID string
	changeTimeNs                   int64
	ownedData                      []byte
	ownedValidated                 bool
}

const subtitleColumns = `s.stream_index, s.codec, s.language, s.title, s.mime_type,
	s.source_hash, s.is_default, s.is_forced, s.is_hearing_impaired,
	s.file_size, s.modified_at, s.relative_path, s.file_identity, s.change_time_ns, s.root_id, s.detached`

func scanStoredSubtitle(row rowScanner, additional ...any) (storedSubtitle, error) {
	var source storedSubtitle
	destinations := []any{&source.Index, &source.Codec, &source.Language, &source.Title,
		&source.MIMEType, &source.Tag, &source.IsDefault, &source.IsForced, &source.IsHearingImpaired,
		&source.Size, &source.ModifiedAt, &source.relativePath, &source.identity, &source.changeTimeNs, &source.rootID, &source.Detached}
	if err := row.Scan(append(destinations, additional...)...); err != nil {
		return storedSubtitle{}, err
	}
	source.ModifiedAt = source.ModifiedAt.UTC()
	source.Filename = filepath.Base(filepath.FromSlash(source.relativePath))
	return source, nil
}

const (
	catalogSubtitleExistsSQL = `SELECT
		EXISTS(SELECT 1 FROM item_subtitles s WHERE s.item_id = ANY($1::text[]) AND s.active),
		EXISTS(SELECT 1 FROM item_owned_subtitles s WHERE s.item_id = ANY($1::text[]) AND s.active),
		EXISTS(SELECT 1 FROM item_bitmap_subtitles s WHERE s.item_id = ANY($1::text[]) AND s.active)`
	catalogSubtitleRowsSQL = "SELECT " + subtitleColumns + `, s.item_id FROM item_subtitles s
		JOIN items i ON i.id = s.item_id AND i.root_id = s.root_id
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE s.item_id = ANY($1::text[]) AND s.active
		ORDER BY s.item_id, s.stream_index`
)

// attachCatalogSubtitles checks all three subtitle tables in one cached query
// and skips empty namespaces, avoiding three sequential round-trips on browse,
// resume, latest, and next-up pages whose items have no external captions.
func attachCatalogSubtitles(ctx context.Context, tx pgx.Tx, cacheStmt bool, items []Item) error {
	ids, positions := initSubtitleAttachment(items)
	if len(ids) == 0 {
		return nil
	}
	var hasExternal, hasOwned, hasBitmap bool
	if err := txQueryRowCached(ctx, tx, cacheStmt, catalogSubtitleExistsSQL, ids).
		Scan(&hasExternal, &hasOwned, &hasBitmap); err != nil {
		return fmt.Errorf("check item subtitle availability: %w", err)
	}
	if !hasExternal && !hasOwned && !hasBitmap {
		return nil
	}
	if hasExternal {
		if err := attachExternalSubtitleRows(ctx, tx, cacheStmt, items, ids, positions); err != nil {
			return err
		}
	}
	if hasOwned {
		if err := attachOwnedSubtitles(ctx, tx, items, ids, positions); err != nil {
			return err
		}
	}
	if hasBitmap {
		if err := attachBitmapSubtitles(ctx, tx, items, ids, positions); err != nil {
			return err
		}
	}
	for index := range items {
		sort.Slice(items[index].Subtitles, func(a, b int) bool { return items[index].Subtitles[a].Index < items[index].Subtitles[b].Index })
		trimSubtitleProjection(&items[index])
	}
	return nil
}

func initSubtitleAttachment(items []Item) ([]string, map[string][]subtitleProjectionPosition) {
	ids := make([]string, 0, len(items))
	positions := make(map[string][]subtitleProjectionPosition, len(items))
	for index := range items {
		items[index].Subtitles = []Subtitle{}
		items[index].BitmapSubtitles = []BitmapSubtitle{}
		items[index].bitmapSubtitleFacts = []storedBitmapSubtitle{}
		if items[index].IsFolder || items[index].Media == nil {
			continue
		}
		if _, exists := positions[items[index].ID]; !exists {
			ids = append(ids, items[index].ID)
		}
		positions[items[index].ID] = append(positions[items[index].ID], subtitleProjectionPosition{index: index, embedded: -2})
	}
	return ids, positions
}

func attachExternalSubtitleRows(ctx context.Context, tx pgx.Tx, cacheStmt bool, items []Item, ids []string, positions map[string][]subtitleProjectionPosition) error {
	rows, err := txQueryCached(ctx, tx, cacheStmt, catalogSubtitleRowsSQL, ids)
	if err != nil {
		return fmt.Errorf("read item subtitles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var itemID string
		source, err := scanStoredSubtitle(rows, &itemID)
		if err != nil {
			return fmt.Errorf("decode item subtitle: %w", err)
		}
		itemPositions := positions[itemID]
		for offset := range itemPositions {
			position := &itemPositions[offset]
			index := position.index
			// Reprobed embedded streams invalidate colliding external indexes even
			// if a following sidecar scan failed before it could reallocate them.
			if source.Index > position.highestEmbeddedIndex(items) && len(items[index].Subtitles) < maxActiveSubtitles {
				items[index].Subtitles = append(items[index].Subtitles, source.Subtitle)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read item subtitle rows: %w", err)
	}
	rows.Close()
	return nil
}

// attachSubtitles uses the caller's authorized transaction and the same item
// snapshot as the surrounding projection. No filesystem work is done here.
func attachSubtitles(ctx context.Context, tx pgx.Tx, items []Item) error {
	ids, positions := initSubtitleAttachment(items)
	if len(ids) == 0 {
		return nil
	}
	if err := attachExternalSubtitleRows(ctx, tx, false, items, ids, positions); err != nil {
		return err
	}
	if err := attachOwnedSubtitles(ctx, tx, items, ids, positions); err != nil {
		return err
	}
	if err := attachBitmapSubtitles(ctx, tx, items, ids, positions); err != nil {
		return err
	}
	for index := range items {
		sort.Slice(items[index].Subtitles, func(a, b int) bool { return items[index].Subtitles[a].Index < items[index].Subtitles[b].Index })
		trimSubtitleProjection(&items[index])
	}
	return nil
}

// The existing item-position entry owns its lazy maximum across all subtitle
// kinds. The -2 sentinel differs from the valid empty-stream maximum of -1.
type subtitleProjectionPosition struct {
	index    int
	embedded int
}

func (position *subtitleProjectionPosition) highestEmbeddedIndex(items []Item) int {
	if position.embedded == -2 {
		position.embedded = highestEmbeddedStreamIndex(items[position.index].Media)
	}
	return position.embedded
}

func highestEmbeddedStreamIndex(info *media.Info) int {
	highest := -1
	if info != nil {
		for _, stream := range info.Streams {
			if stream.Index > highest {
				highest = stream.Index
			}
		}
	}
	return highest
}

func subtitleMIME(codec string) string {
	switch strings.ToLower(codec) {
	case "srt":
		return "application/x-subrip"
	case "vtt":
		return "text/vtt"
	case "ass":
		return "text/x-ssa"
	case "ssa":
		return "text/x-ssa"
	default:
		return ""
	}
}

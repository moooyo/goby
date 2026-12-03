package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
)

// SubtitlePreextractCandidate identifies one indexed video item with at least
// one embedded text subtitle track and carries its sealed read version so the
// idle pre-extractor can skip already-cached items without storage I/O.
type SubtitlePreextractCandidate struct {
	ItemID   string
	SourceID string
	Version  MediaSourceReadVersion
}

// SubtitlePreextractCursor marks the last item examined in the newest-first
// subtitle pre-extraction order so sweeps can paginate through the full catalog
// instead of starving items beyond the newest batch.
type SubtitlePreextractCursor struct {
	CreatedAt time.Time
	ItemID    string
}

// ListEmbeddedTextSubtitleCandidates returns newest-first video items that
// contain embedded text subtitle streams eligible for durable pre-extraction.
func (s *Store) ListEmbeddedTextSubtitleCandidates(ctx context.Context, limit int) ([]SubtitlePreextractCandidate, error) {
	candidates, _, err := s.ListEmbeddedTextSubtitleCandidatesAfter(ctx, nil, limit)
	return candidates, err
}

// ListEmbeddedTextSubtitleCandidatesAfter returns one newest-first page of
// eligible video items strictly after cursor (when non-nil) together with the
// cursor for the next page (nil when the catalog end is reached).
func (s *Store) ListEmbeddedTextSubtitleCandidatesAfter(ctx context.Context, cursor *SubtitlePreextractCursor, limit int) ([]SubtitlePreextractCandidate, *SubtitlePreextractCursor, error) {
	if s == nil || s.pool == nil {
		return nil, nil, ErrUnavailable
	}
	if limit <= 0 {
		limit = 256
	}
	if limit > 2048 {
		limit = 2048
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: begin subtitle preextract scan: %w", ErrUnavailable, err)
	}
	defer tx.Rollback(ctx)

	var rows pgx.Rows
	if cursor != nil && !cursor.CreatedAt.IsZero() && cursor.ItemID != "" {
		rows, err = tx.Query(ctx, `SELECT i.id, i.library_id, i.type, i.path, i.media,
			i.relative_path, i.file_identity, i.file_size, i.modified_at, i.created_at,
			r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision
			FROM items i
			JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
			WHERE NOT i.is_folder
			  AND i.media IS NOT NULL
			  AND i.type IN ('Movie', 'Episode', 'Video')
			  AND (i.created_at < $1 OR (i.created_at = $1 AND i.id > $2))
			  AND EXISTS (
			    SELECT 1
			    FROM jsonb_array_elements(COALESCE(i.media->'Streams', '[]'::jsonb)) elem
			    WHERE elem->>'CodecType' = 'subtitle'
			      AND NOT COALESCE((elem->>'IsExternal')::boolean, false)
			      AND lower(COALESCE(elem->>'Codec', '')) IN ('ass', 'ssa', 'srt', 'subrip', 'text', 'mov_text', 'vtt', 'webvtt')
			  )
			ORDER BY i.created_at DESC, i.id ASC
			LIMIT $3`, cursor.CreatedAt, cursor.ItemID, limit)
	} else {
		rows, err = tx.Query(ctx, `SELECT i.id, i.library_id, i.type, i.path, i.media,
			i.relative_path, i.file_identity, i.file_size, i.modified_at, i.created_at,
			r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision
			FROM items i
			JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
			WHERE NOT i.is_folder
			  AND i.media IS NOT NULL
			  AND i.type IN ('Movie', 'Episode', 'Video')
			  AND EXISTS (
			    SELECT 1
			    FROM jsonb_array_elements(COALESCE(i.media->'Streams', '[]'::jsonb)) elem
			    WHERE elem->>'CodecType' = 'subtitle'
			      AND NOT COALESCE((elem->>'IsExternal')::boolean, false)
			      AND lower(COALESCE(elem->>'Codec', '')) IN ('ass', 'ssa', 'srt', 'subrip', 'text', 'mov_text', 'vtt', 'webvtt')
			  )
			ORDER BY i.created_at DESC, i.id ASC
			LIMIT $1`, limit)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: query subtitle preextract candidates: %w", ErrUnavailable, err)
	}
	defer rows.Close()

	var snapshots []indexedMediaSource
	fetched := 0
	var lastCursor SubtitlePreextractCursor
	for rows.Next() {
		var snapshot indexedMediaSource
		var modified *time.Time
		var createdAt time.Time
		var encoded []byte
		item := &snapshot.mediaFile.Item
		if err := rows.Scan(&item.ID, &item.LibraryID, &item.Type, &item.Path, &encoded,
			&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified, &createdAt,
			&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath, &snapshot.rootBindingRevision); err != nil {
			return nil, nil, fmt.Errorf("%w: scan subtitle preextract candidate: %w", ErrUnavailable, err)
		}
		fetched++
		lastCursor = SubtitlePreextractCursor{CreatedAt: createdAt, ItemID: item.ID}
		if len(encoded) == 0 || string(encoded) == "null" {
			continue
		}
		item.Media = &media.Info{}
		if err := json.Unmarshal(encoded, item.Media); err != nil {
			continue
		}
		snapshot, err = prepareIndexedMediaSourceSnapshot(snapshot, "", modified, true)
		if err != nil {
			continue
		}
		snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
		if err != nil {
			continue
		}
		snapshots = append(snapshots, snapshot)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("%w: iterate subtitle preextract candidates: %w", ErrUnavailable, err)
	}

	candidates := make([]SubtitlePreextractCandidate, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if err := captureMediaPublicationRead(ctx, tx, &snapshot); err != nil {
			continue
		}
		if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
			continue
		}
		version := snapshot.mediaFile.ReadVersion()
		if version == (MediaSourceReadVersion{}) {
			continue
		}
		candidates = append(candidates, SubtitlePreextractCandidate{
			ItemID:   snapshot.mediaFile.Item.ID,
			SourceID: snapshot.mediaFile.SourceID,
			Version:  version,
		})
	}
	var nextCursor *SubtitlePreextractCursor
	if fetched == limit && !lastCursor.CreatedAt.IsZero() && lastCursor.ItemID != "" {
		next := lastCursor
		nextCursor = &next
	}
	return candidates, nextCursor, nil
}

// OpenBackgroundSubtitlePreextractSource opens an indexed video file for idle
// system-owned subtitle pre-extraction under the background primary-I/O class,
// applying the same rooted descriptor and publication checks as viewer reads.
func (s *Store) OpenBackgroundSubtitlePreextractSource(ctx context.Context, itemID, sourceID string) (*os.File, MediaFile, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') || strings.ContainsRune(sourceID, '\x00') {
		return nil, MediaFile{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return nil, MediaFile{}, ErrUnavailable
	}
	return s.runPreparedMediaSourceWorker(ctx, true, func(ctx context.Context) (mediaSourceRootHint, error) {
		return s.readMediaSourceRootHint(ctx, itemID)
	}, func(ctx context.Context) (*os.File, MediaFile, error) {
		snapshot, err := s.readBackgroundSubtitlePreextractSnapshot(ctx, itemID, sourceID)
		if err != nil {
			return nil, MediaFile{}, err
		}
		snapshot.mediaFile.primaryReadProof.class = primaryio.Background
		file, err := s.openPublicMediaSource(ctx, snapshot)
		if err != nil {
			return nil, MediaFile{}, err
		}
		return file, snapshot.mediaFile, nil
	}, func(ctx context.Context) error {
		_, err := s.readBackgroundSubtitlePreextractSnapshot(ctx, itemID, sourceID)
		return err
	})
}

func (s *Store) readBackgroundSubtitlePreextractSnapshot(ctx context.Context, itemID, sourceID string) (indexedMediaSource, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: begin background subtitle open: %w", ErrUnavailable, err)
	}
	defer tx.Rollback(ctx)
	var snapshot indexedMediaSource
	var modified *time.Time
	var encoded []byte
	item := &snapshot.mediaFile.Item
	err = tx.QueryRow(ctx, `SELECT i.id, i.library_id, i.type, i.path, i.media,
		i.relative_path, i.file_identity, i.file_size, i.modified_at,
		r.id, r.library_id, r.path, r.allowed_path, r.relative_path, r.binding_revision
		FROM items i
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		WHERE i.id = $1 AND NOT i.is_folder AND i.media IS NOT NULL
		  AND i.type IN ('Movie', 'Episode', 'Video')`, itemID).
		Scan(&item.ID, &item.LibraryID, &item.Type, &item.Path, &encoded,
			&snapshot.relativePath, &snapshot.identity, &snapshot.mediaFile.Size, &modified,
			&snapshot.root.id, &snapshot.root.libraryID, &snapshot.root.path, &snapshot.root.allowedPath, &snapshot.root.relativePath, &snapshot.rootBindingRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexedMediaSource{}, ErrNotFound
	}
	if err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: read background subtitle snapshot: %w", ErrUnavailable, err)
	}
	if len(encoded) != 0 && string(encoded) != "null" {
		item.Media = &media.Info{}
		if err := json.Unmarshal(encoded, item.Media); err != nil {
			return indexedMediaSource{}, fmt.Errorf("%w: decode background subtitle snapshot: %w", ErrUnavailable, err)
		}
	}
	snapshot, err = prepareIndexedMediaSourceSnapshot(snapshot, sourceID, modified, true)
	if err != nil {
		return indexedMediaSource{}, err
	}
	snapshot, err = finishIndexedMediaSourceSnapshot(snapshot)
	if err != nil {
		return indexedMediaSource{}, err
	}
	if err := captureMediaPublicationRead(ctx, tx, &snapshot); err != nil {
		return indexedMediaSource{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return indexedMediaSource{}, fmt.Errorf("%w: complete background subtitle snapshot: %w", ErrUnavailable, err)
	}
	if err := s.sealPrimaryMediaReadSnapshot(ctx, &snapshot); err != nil {
		return indexedMediaSource{}, err
	}
	return snapshot, nil
}

// HasActiveForegroundMediaWork reports whether any active viewer playback,
// encoding job, or library scan is present so idle background pre-extraction
// can yield storage and network bandwidth immediately.
func (s *Store) HasActiveForegroundMediaWork(ctx context.Context) (bool, error) {
	if s == nil || s.pool == nil {
		return true, ErrUnavailable
	}
	var active bool
	err := s.pool.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM play_sessions WHERE expires_at > now() AND state IN ('Prepared', 'Playing', 'Paused'))
		OR EXISTS (SELECT 1 FROM encoding_jobs WHERE state IN ('queued', 'running'))
		OR EXISTS (SELECT 1 FROM scan_jobs WHERE status IN ('Queued', 'Running'))`).Scan(&active)
	if err != nil {
		return true, fmt.Errorf("%w: check foreground media activity: %w", ErrUnavailable, err)
	}
	return active, nil
}

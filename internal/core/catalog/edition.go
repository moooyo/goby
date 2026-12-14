package catalog

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

var ErrEditionConflict = errors.New("catalog: version moved, changed or has no undo history")
var ErrInvalidEdition = errors.New("catalog: invalid edition key or revision")

// The previous value belongs to one version, not a mutable label or file path.
// NULL means no undo; an empty previous key restores automatic matching.
type EditionState struct {
	Key      string `json:"edition_key"`
	Revision int64  `json:"edition_revision"`
	CanUndo  bool   `json:"can_undo_edition"`
}

type editionRepository interface {
	UpdateEdition(context.Context, int64, int64, int64, string, bool) (EditionState, int64, error)
}

func (s *Service) UpdateEdition(ctx context.Context, itemID, versionID, revision int64, key string, undo bool) (EditionState, error) {
	repo, ok := s.repo.(editionRepository)
	if !ok {
		return EditionState{}, ErrUnsupportedIdentityGraph
	}
	key = strings.TrimSpace(key)
	if revision < 0 || itemID <= 0 || versionID <= 0 || !utf8.ValidString(key) || utf8.RuneCountInString(key) > 80 || strings.IndexFunc(key, unicode.IsControl) >= 0 || (undo && key != "") {
		return EditionState{}, ErrInvalidEdition
	}
	state, libraryID, err := repo.UpdateEdition(ctx, itemID, versionID, revision, key, undo)
	if err != nil {
		return EditionState{}, err
	}
	s.InvalidateDetail(itemID)
	_ = bus.PublishCatalogWakeup(ctx, s.eventBus, map[string]any{"library_id": libraryID, "item_ids": []int64{itemID}, "immediate": true})
	return state, nil
}

func (r *PGRepository) UpdateEdition(ctx context.Context, itemID, versionID, revision int64, key string, undo bool) (EditionState, int64, error) {
	var state EditionState
	var libraryID int64
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE media_versions AS v SET
			edition_key = CASE WHEN $5 THEN v.previous_edition_key ELSE $4 END,
			previous_edition_key = CASE WHEN $5 THEN NULL ELSE v.edition_key END,
			edition_revision = v.edition_revision + 1
		FROM catalog_items i WHERE i.id = $1 AND v.item_id = i.id AND v.id = $2 AND v.edition_revision = $3
		AND (($5 AND v.previous_edition_key IS NOT NULL) OR (NOT $5 AND v.edition_key <> $4))
		RETURNING i.library_id,v.edition_key,v.edition_revision,v.previous_edition_key IS NOT NULL`, itemID, versionID, revision, key, undo).Scan(&libraryID, &state.Key, &state.Revision, &state.CanUndo)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEditionConflict
		}
		if err != nil {
			return err
		}
		return pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{Op: pg.SearchOutboxUpsert, LibraryID: libraryID, ItemIDs: []int64{itemID}})
	})
	return state, libraryID, err
}

package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// CatalogLetters reports the nonempty pinyin groups for the same visible rows
// as the catalog page, ignoring its sort position and pagination.
func (s *Service) CatalogLetters(ctx context.Context, access UserAccess, filter LongTailFilter) ([]string, error) {
	repo, ok := s.repo.(interface {
		QueryCatalogLetters(context.Context, UserAccess, LongTailFilter) ([]string, error)
	})
	if !ok {
		return nil, nil
	}
	return repo.QueryCatalogLetters(ctx, access, filter)
}

func (r *PGRepository) QueryCatalogLetters(ctx context.Context, access UserAccess, filter LongTailFilter) ([]string, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	query, args, ok := buildLongTailSQL(access, filter, true)
	if !ok {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, query, append([]any{pgx.QueryExecModeExec}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("catalog: query pinyin groups: %w", err)
	}
	defer rows.Close()
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

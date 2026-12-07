package library

import (
	"context"
	"fmt"

	"github.com/moooyo/goby/internal/database"
)

// OverviewCounts summarizes user-visible library and ordinary catalog item counts
// for the administrative overview.
type OverviewCounts struct {
	Libraries int
	Items     int
}

// OverviewCounts returns counts of user-visible libraries (excluding synthetic
// collections) and ordinary non-folder catalog items.
func (s *Store) OverviewCounts(ctx context.Context) (OverviewCounts, error) {
	var counts OverviewCounts
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM libraries WHERE id <> $1),
		(SELECT count(*) FROM items i WHERE NOT i.is_folder AND `+database.CatalogOrdinaryItemSQL("i")+`)`,
		CollectionsLibraryID).Scan(&counts.Libraries, &counts.Items)
	if err != nil {
		return OverviewCounts{}, fmt.Errorf("read library overview counts: %w", err)
	}
	return counts, nil
}

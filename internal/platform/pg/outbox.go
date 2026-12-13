package pg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/bus"
)

// Search outbox operation codes stored in search_outbox.op.
const (
	SearchOutboxUpsert         int16 = 1
	SearchOutboxDelete         int16 = 2
	SearchOutboxDeleteLibrary  int16 = 3
	SearchOutboxReindexLibrary int16 = 4
)

// LibraryCountKey identifies one (library_id, kind) bucket in library_item_counts.
type LibraryCountKey struct {
	LibraryID int64
	Kind      string
}

// TxEventPublisher is implemented by *bus.PGBus for publishing durable cluster
// events atomically inside an existing PostgreSQL transaction.
type TxEventPublisher interface {
	PublishTx(ctx context.Context, tx pgx.Tx, topic bus.Topic, payload any) (int64, error)
}

var _ TxEventPublisher = (*bus.PGBus)(nil)

type txExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// RecordSearchOutboxTx inserts one coalesced row into search_outbox inside tx.
// For item-level ops (SearchOutboxUpsert / SearchOutboxDelete), positive itemIDs
// are deduplicated and sorted ascending; empty slices are skipped without writing.
// For library-level ops (SearchOutboxDeleteLibrary / SearchOutboxReindexLibrary),
// non-positive libraryIDs are skipped and item_ids is written as an empty array.
func RecordSearchOutboxTx(ctx context.Context, tx pgx.Tx, op int16, libraryID int64, itemIDs []int64) error {
	if tx == nil {
		return errors.New("pg: nil tx in RecordSearchOutboxTx")
	}
	return recordSearchOutboxExec(ctx, tx, op, libraryID, itemIDs)
}

func recordSearchOutboxExec(ctx context.Context, exec txExecer, op int16, libraryID int64, itemIDs []int64) error {
	switch op {
	case SearchOutboxUpsert, SearchOutboxDelete:
		normIDs := normalizePositiveItemIDs(itemIDs)
		if len(normIDs) == 0 {
			return nil
		}
		if libraryID < 0 {
			libraryID = 0
		}
		if _, err := exec.Exec(ctx, `
			INSERT INTO search_outbox (op, item_ids, library_id)
			VALUES ($1, $2::bigint[], $3)`,
			op, normIDs, libraryID,
		); err != nil {
			return fmt.Errorf("pg: insert search_outbox (op=%d): %w", op, err)
		}
		return nil

	case SearchOutboxDeleteLibrary, SearchOutboxReindexLibrary:
		if libraryID <= 0 {
			return nil
		}
		if _, err := exec.Exec(ctx, `
			INSERT INTO search_outbox (op, item_ids, library_id)
			VALUES ($1, '{}'::bigint[], $2)`,
			op, libraryID,
		); err != nil {
			return fmt.Errorf("pg: insert search_outbox (op=%d, library=%d): %w", op, libraryID, err)
		}
		return nil

	default:
		return fmt.Errorf("pg: invalid search_outbox op %d", op)
	}
}

// ApplyLibraryItemCountDeltasTx applies net (library_id, kind) item_count deltas
// to library_item_counts inside tx in deterministic (library_id ASC, kind ASC)
// lock order to prevent deadlocks across concurrent transactions.
// Zero deltas are skipped; negative deltas clamp at 0 matching the prior SQL
// trigger semantics.
func ApplyLibraryItemCountDeltasTx(ctx context.Context, tx pgx.Tx, deltas map[LibraryCountKey]int) error {
	if tx == nil {
		return errors.New("pg: nil tx in ApplyLibraryItemCountDeltasTx")
	}
	return applyLibraryItemCountDeltasExec(ctx, tx, deltas)
}

type countDeltaEntry struct {
	key   LibraryCountKey
	delta int
}

func applyLibraryItemCountDeltasExec(ctx context.Context, exec txExecer, deltas map[LibraryCountKey]int) error {
	if len(deltas) == 0 {
		return nil
	}
	entries := make([]countDeltaEntry, 0, len(deltas))
	for k, d := range deltas {
		if d == 0 || k.LibraryID <= 0 || k.Kind == "" {
			continue
		}
		entries = append(entries, countDeltaEntry{key: k, delta: d})
	}
	if len(entries) == 0 {
		return nil
	}

	slices.SortFunc(entries, func(a, b countDeltaEntry) int {
		if a.key.LibraryID < b.key.LibraryID {
			return -1
		}
		if a.key.LibraryID > b.key.LibraryID {
			return 1
		}
		return strings.Compare(a.key.Kind, b.key.Kind)
	})

	for _, e := range entries {
		if e.delta > 0 {
			if _, err := exec.Exec(ctx, `
				INSERT INTO library_item_counts (library_id, kind, item_count)
				SELECT $1, $2, $3
				WHERE EXISTS (SELECT 1 FROM libraries WHERE id = $1)
				ON CONFLICT (library_id, kind) DO UPDATE SET
					item_count = library_item_counts.item_count + EXCLUDED.item_count`,
				e.key.LibraryID, e.key.Kind, e.delta,
			); err != nil {
				return fmt.Errorf("pg: increment library_item_counts (%d, %s): %w", e.key.LibraryID, e.key.Kind, err)
			}
		} else {
			if _, err := exec.Exec(ctx, `
				UPDATE library_item_counts
				SET item_count = GREATEST(0, item_count + $3)
				WHERE library_id = $1 AND kind = $2`,
				e.key.LibraryID, e.key.Kind, e.delta,
			); err != nil {
				return fmt.Errorf("pg: decrement library_item_counts (%d, %s): %w", e.key.LibraryID, e.key.Kind, err)
			}
		}
	}
	return nil
}

// NormalizeLowerTags trims whitespace, lowercases, drops empty strings,
// deduplicates, and sorts tags in canonical ascending order. Always returns a
// non-nil slice so PostgreSQL TEXT[] NOT NULL columns never receive NULL.
func NormalizeLowerTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// PublishOrDeferCatalogDeltaTx publishes a TopicCatalogDelta event atomically
// inside tx when eventBus implements TxEventPublisher (*bus.PGBus), returning a
// no-op postCommit callback. For non-transactional buses (*bus.NATSBus,
// *bus.MemoryBus), it returns a postCommit callback to invoke after tx.Commit().
func PublishOrDeferCatalogDeltaTx(
	ctx context.Context,
	tx pgx.Tx,
	eventBus bus.Bus,
	payload any,
) (postCommit func(), err error) {
	if eventBus == nil {
		return func() {}, nil
	}
	if txPub, ok := eventBus.(TxEventPublisher); ok && tx != nil {
		if _, err := txPub.PublishTx(ctx, tx, bus.TopicCatalogDelta, payload); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	return func() {
		_ = eventBus.Publish(ctx, bus.TopicCatalogDelta, payload)
	}, nil
}

func normalizePositiveItemIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

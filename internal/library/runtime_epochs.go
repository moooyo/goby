package library

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/cachebus"
)

const (
	// Scalar subquery expressions reading the monotonic invalidation sequence
	// counters directly inside larger single-RTT statements.
	runtimeAuthEpochExprSQL    = `(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq)`
	runtimeCatalogEpochExprSQL = `(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq)`

	// Standalone queries reading runtime invalidation epochs.
	readRuntimeEpochsSQL = "SELECT\n\t" + runtimeAuthEpochExprSQL + ",\n\t" + runtimeCatalogEpochExprSQL

	readCatalogEpochOnlySQL = `SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq`

	readCatalogEpochSnapshotSQL = "SELECT\n\t" + runtimeCatalogEpochExprSQL + ",\n\t(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot()))"
)

type runtimeEpochResult struct {
	authEpoch    int64
	catalogEpoch int64
	err          error
}

// runtimeEpochVerifier coalesces concurrent epoch checks while preserving
// strict linearizability via cachebus.EpochCoalescer.
type runtimeEpochVerifier struct {
	cachebus.EpochCoalescer[runtimeEpochResult]
}

func (s *Store) queryRuntimeEpochs(ctx context.Context) runtimeEpochResult {
	var res runtimeEpochResult
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readRuntimeEpochsSQL, pgx.QueryExecModeCacheStatement)
	} else {
		row = s.pool.QueryRow(ctx, readRuntimeEpochsSQL)
	}
	res.err = row.Scan(&res.authEpoch, &res.catalogEpoch)
	return res
}

func (s *Store) readRuntimeEpochsLinearizable(ctx context.Context) (int64, int64, error) {
	res, err := s.runtimeEpochs.Do(ctx, s.ctx, 5*time.Second, s.queryRuntimeEpochs)
	if err != nil {
		return 0, 0, err
	}
	return res.authEpoch, res.catalogEpoch, res.err
}

func readCatalogEpochInTx(ctx context.Context, tx pgx.Tx, cacheStmt bool) (int64, error) {
	var epoch int64
	if err := txQueryRowCached(ctx, tx, cacheStmt, readCatalogEpochOnlySQL).Scan(&epoch); err != nil {
		return 0, err
	}
	return epoch, nil
}

func readCatalogEpochSnapshotInTx(ctx context.Context, tx pgx.Tx, cacheStmt bool) (int64, bool, error) {
	var epoch int64
	var snapshotClean bool
	if err := txQueryRowCached(ctx, tx, cacheStmt, readCatalogEpochSnapshotSQL).Scan(&epoch, &snapshotClean); err != nil {
		return 0, false, err
	}
	return epoch, snapshotClean, nil
}

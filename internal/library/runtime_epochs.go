package library

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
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

type runtimeEpochBatch struct {
	done chan struct{}
	res  runtimeEpochResult
}

// runtimeEpochVerifier coalesces concurrent epoch checks while preserving
// strict linearizability: any caller that arrives while a check is already in
// flight waits for the NEXT check, which starts strictly after the caller
// arrived and therefore observes every DB commit preceding that arrival.
type runtimeEpochVerifier struct {
	mu        sync.Mutex
	inFlight  bool
	next      *runtimeEpochBatch
	checks    atomic.Uint64
	coalesced atomic.Uint64
}

func (s *Store) queryRuntimeEpochs(ctx context.Context) runtimeEpochResult {
	s.runtimeEpochs.checks.Add(1)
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
	v := &s.runtimeEpochs
	v.mu.Lock()
	if !v.inFlight {
		v.inFlight = true
		v.mu.Unlock()
		res := s.queryRuntimeEpochs(ctx)
		v.mu.Lock()
		pending := v.next
		v.next = nil
		if pending == nil {
			v.inFlight = false
			v.mu.Unlock()
		} else {
			v.mu.Unlock()
			go s.drainRuntimeEpochBatches(pending)
		}
		return res.authEpoch, res.catalogEpoch, res.err
	}
	batch := v.next
	if batch == nil {
		batch = &runtimeEpochBatch{done: make(chan struct{})}
		v.next = batch
	}
	v.mu.Unlock()
	v.coalesced.Add(1)
	select {
	case <-batch.done:
		return batch.res.authEpoch, batch.res.catalogEpoch, batch.res.err
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
}

func (s *Store) drainRuntimeEpochBatches(current *runtimeEpochBatch) {
	v := &s.runtimeEpochs
	for current != nil {
		baseCtx := s.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		queryCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		res := s.queryRuntimeEpochs(queryCtx)
		cancel()
		current.res = res
		close(current.done)

		v.mu.Lock()
		current = v.next
		v.next = nil
		if current == nil {
			v.inFlight = false
		}
		v.mu.Unlock()
	}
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

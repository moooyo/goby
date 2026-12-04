package library

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func txExecCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, sql string, args ...any) (pgconn.CommandTag, error) {
	if !cacheStmt {
		return tx.Exec(ctx, sql, args...)
	}
	all := make([]any, 1, len(args)+1)
	all[0] = pgx.QueryExecModeCacheStatement
	all = append(all, args...)
	return tx.Exec(ctx, sql, all...)
}

func txQueryRowCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, sql string, args ...any) pgx.Row {
	if !cacheStmt {
		return tx.QueryRow(ctx, sql, args...)
	}
	all := make([]any, 1, len(args)+1)
	all[0] = pgx.QueryExecModeCacheStatement
	all = append(all, args...)
	return tx.QueryRow(ctx, sql, all...)
}

func txQueryCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, sql string, args ...any) (pgx.Rows, error) {
	if !cacheStmt {
		return tx.Query(ctx, sql, args...)
	}
	all := make([]any, 1, len(args)+1)
	all[0] = pgx.QueryExecModeCacheStatement
	all = append(all, args...)
	return tx.Query(ctx, sql, all...)
}

func poolQueryRowCached(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) pgx.Row {
	if !usePoolCachedStatement(pool) {
		return pool.QueryRow(ctx, sql, args...)
	}
	all := make([]any, 1, len(args)+1)
	all[0] = pgx.QueryExecModeCacheStatement
	all = append(all, args...)
	return pool.QueryRow(ctx, sql, all...)
}

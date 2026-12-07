// Package catalogowner defines the transaction ownership interfaces shared
// between the catalog store and internal domain repositories without coupling
// those repositories to internal/library.
package catalogowner

import (
	"context"

	"github.com/jackc/pgx/v5/pgconn"
)

// OwnedTransactions supplies bounded transactions on the session that owns the
// catalog. It is intended for trusted internal repositories, not arbitrary SQL.
type OwnedTransactions interface {
	WithOwnedTx(context.Context, func(OwnedTx) error) error
}

// OwnedTx deliberately exposes no connection or transaction-control methods.
// Its statements use the protected transaction context, not a request context.
type OwnedTx interface {
	Exec(string, ...any) (pgconn.CommandTag, error)
	QueryRow(string, ...any) OwnedRow
	Query(string, ...any) (OwnedRows, error)
}

type OwnedRow interface {
	Scan(...any) error
}

// OwnedRows never exposes raw pgx rows, values, connections, or protocol state.
// Unclosed rows are closed before the callback's transaction is completed.
type OwnedRows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}

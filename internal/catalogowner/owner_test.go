package catalogowner_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/moooyo/goby/internal/catalogowner"
)

type stubRow struct{ value string }

func (r stubRow) Scan(dest ...any) error {
	if len(dest) == 1 {
		if target, ok := dest[0].(*string); ok {
			*target = r.value
		}
	}
	return nil
}

type stubRows struct {
	items []string
	index int
}

func (r *stubRows) Next() bool {
	if r.index >= len(r.items) {
		return false
	}
	r.index++
	return true
}

func (r *stubRows) Scan(dest ...any) error {
	if len(dest) == 1 {
		if target, ok := dest[0].(*string); ok {
			*target = r.items[r.index-1]
		}
	}
	return nil
}

func (r *stubRows) Err() error { return nil }
func (r *stubRows) Close()     {}

type stubTx struct {
	rowValue string
	rows     []string
}

func (tx stubTx) Exec(string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (tx stubTx) QueryRow(string, ...any) catalogowner.OwnedRow {
	return stubRow{value: tx.rowValue}
}

func (tx stubTx) Query(string, ...any) (catalogowner.OwnedRows, error) {
	return &stubRows{items: tx.rows}, nil
}

type stubOwner struct{ tx stubTx }

func (o stubOwner) WithOwnedTx(_ context.Context, fn func(catalogowner.OwnedTx) error) error {
	return fn(o.tx)
}

func TestOwnedTransactionsContract(t *testing.T) {
	var owner catalogowner.OwnedTransactions = stubOwner{tx: stubTx{rowValue: "ok", rows: []string{"a", "b"}}}
	err := owner.WithOwnedTx(context.Background(), func(tx catalogowner.OwnedTx) error {
		tag, err := tx.Exec("UPDATE demo SET x = 1")
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("unexpected Exec result: tag=%v err=%v", tag, err)
		}
		var got string
		if err := tx.QueryRow("SELECT 'ok'").Scan(&got); err != nil || got != "ok" {
			t.Fatalf("unexpected QueryRow result: got=%q err=%v", got, err)
		}
		rows, err := tx.Query("SELECT x")
		if err != nil {
			t.Fatalf("Query failed: %v", err)
		}
		defer rows.Close()
		var collected []string
		for rows.Next() {
			var item string
			if err := rows.Scan(&item); err != nil {
				t.Fatalf("Scan failed: %v", err)
			}
			collected = append(collected, item)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows.Err: %v", err)
		}
		if len(collected) != 2 || collected[0] != "a" || collected[1] != "b" {
			t.Fatalf("unexpected rows: %v", collected)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithOwnedTx failed: %v", err)
	}
}

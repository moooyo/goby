package pgtest

import (
	"context"
	"testing"
)

func TestReplaceDatabaseURL(t *testing.T) {
	got, err := replaceDatabaseURL("postgres://goby:secret@127.0.0.1:5432/goby_test?sslmode=disable", "goby_t_1_2")
	if err != nil {
		t.Fatalf("replaceDatabaseURL uri: %v", err)
	}
	want := "postgres://goby:secret@127.0.0.1:5432/goby_t_1_2?sslmode=disable"
	if got != want {
		t.Fatalf("uri got %q, want %q", got, want)
	}

	gotDSN, err := replaceDatabaseURL("host=127.0.0.1 port=5432 user=goby dbname=goby_test sslmode=disable", "goby_t_1_3")
	if err != nil {
		t.Fatalf("replaceDatabaseURL dsn: %v", err)
	}
	wantDSN := "host=127.0.0.1 port=5432 user=goby sslmode=disable dbname=goby_t_1_3"
	if gotDSN != wantDSN {
		t.Fatalf("dsn got %q, want %q", gotDSN, wantDSN)
	}
}

func TestOpenParallelIsolation(t *testing.T) {
	t.Run("a", func(t *testing.T) {
		t.Parallel()
		pool := Open(t)
		SeedUser(t, pool, 1, "alice", "user")
		var count int
		if err := pool.QueryRow(context.Background(), "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 1 {
			t.Fatalf("want 1 user, got %d", count)
		}
	})
	t.Run("b", func(t *testing.T) {
		t.Parallel()
		pool := Open(t)
		var count int
		if err := pool.QueryRow(context.Background(), "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 0 {
			t.Fatalf("want isolated db with 0 users, got %d", count)
		}
	})
}

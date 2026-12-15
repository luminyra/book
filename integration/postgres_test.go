//go:build integration

package integration

import (
	"database/sql"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/luminyra/book"
	"github.com/luminyra/book/booktest"
	"github.com/luminyra/cask"
)

var schemas atomic.Int64

func postgres() database {
	return database{
		dialect: cask.Postgres,
		open: func(t *testing.T) *sql.DB {
			dsn := os.Getenv("POSTGRES_DSN")
			if dsn == "" {
				t.Skip("set POSTGRES_DSN or run make integration")
			}
			pool, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxOpenConns(32)
			t.Cleanup(func() { _ = pool.Close() })
			if err := pool.PingContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			return pool
		},
		// Each test gets a schema of its own, so tests share one database.
		prefix: func(t *testing.T, db *cask.DB) string {
			name := fmt.Sprintf("book_test_%d_%d", os.Getpid(), schemas.Add(1))
			if _, err := db.Exec(t.Context(), "CREATE SCHEMA "+name); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.Exec(t.Context(), "DROP SCHEMA "+name+" CASCADE") })
			return name + ".book"
		},
	}
}

func TestPostgresLedger(t *testing.T) {
	booktest.Run(t, booktest.Harness{New: postgres().ledger, Concurrency: 64})
}

func TestPostgresTransactions(t *testing.T) { testTransactions(t, postgres()) }

func TestPostgresSetup(t *testing.T) { testSetup(t, postgres()) }

// TestPostgresStress transfers between a few accounts from many
// goroutines, in both directions, so that transactions lock the same rows
// in every order; locking in ID order keeps them from deadlocking, and the
// totals still balance.
func TestPostgresStress(t *testing.T) {
	l := postgres().ledger(t, book.Config{})
	ctx := t.Context()
	ids := []string{"a", "b", "c", "d"}
	for _, id := range ids {
		if _, err := l.Open(ctx, book.Account{ID: id, Currency: "USD", Normal: book.Debit}); err != nil {
			t.Fatal(err)
		}
	}
	var failed atomic.Int32
	done := make(chan struct{})
	const workers, rounds = 32, 40
	for w := range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			for r := range rounds {
				from, to := ids[(w+r)%4], ids[(w+r+1+w%3)%4]
				_, err := l.Post(ctx,
					book.Transfer{ID: fmt.Sprintf("%d:%d:1", w, r), Debit: from, Credit: to, Amount: int64(r + 1)},
					book.Transfer{ID: fmt.Sprintf("%d:%d:2", w, r), Debit: to, Credit: from, Amount: 1},
				)
				if err != nil {
					failed.Add(1)
					t.Errorf("post: %v", err)
					return
				}
			}
		}()
	}
	for range workers {
		<-done
	}
	var debits, credits, sum int64
	for _, id := range ids {
		a, err := l.Account(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		debits += a.DebitsPosted
		credits += a.CreditsPosted
		sum += a.Balance()
	}
	if debits != credits || sum != 0 || failed.Load() != 0 {
		t.Fatalf("debits %d credits %d sum %d failed %d", debits, credits, sum, failed.Load())
	}
	entries, err := l.Entries(ctx, "a", book.Page{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var balance int64
	for _, e := range entries {
		balance += e.Change(book.Debit)
		if e.Balance != balance {
			t.Fatalf("entry %d: balance %d, running %d", e.Seq, e.Balance, balance)
		}
	}
}

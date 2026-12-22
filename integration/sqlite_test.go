package integration

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/luminyra/book"
	"github.com/luminyra/book/booktest"
	"github.com/luminyra/cask"
	_ "modernc.org/sqlite"
)

func sqlite() database {
	return database{
		dialect: cask.SQLite,
		open: func(t *testing.T) *sql.DB {
			path := filepath.Join(t.TempDir(), "book.sqlite")
			pool, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_time_format=sqlite")
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = pool.Close() })
			return pool
		},
	}
}

func TestSQLiteLedger(t *testing.T) {
	booktest.Run(t, booktest.Harness{New: sqlite().ledger, Concurrency: 8})
}

func TestSQLiteTransactions(t *testing.T) { testTransactions(t, sqlite()) }

func TestSQLiteSetup(t *testing.T) { testSetup(t, sqlite()) }

func TestSQLiteSchema(t *testing.T) {
	db := sqlite()
	l, err := book.New(db.cask(t), book.Config{Prefix: "ledger"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Creating them again changes nothing.
	if err := l.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Open(t.Context(), book.Account{ID: "a", Currency: "USD", Normal: book.Debit}); err != nil {
		t.Fatal(err)
	}
}

// Rows that do not decode fail the read, for one row and for a list.
func TestSQLiteCorruptRows(t *testing.T) {
	d := sqlite()
	db := d.cask(t)
	l, err := book.New(db, book.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := l.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := l.Open(ctx, book.Account{ID: id, Currency: "USD", Normal: book.Debit}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Post(ctx, book.Transfer{ID: "t", Debit: "a", Credit: "b", Amount: 1}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"UPDATE book_entries SET created_at = 'yesterday'", "UPDATE book_accounts SET metadata = '[1]' WHERE id = 'b'"} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Entries(ctx, "a", book.Page{}); err == nil {
		t.Error("entries with a corrupt time")
	}
	if _, err := l.Account(ctx, "b"); err == nil || errors.Is(err, book.ErrNotFound) {
		t.Errorf("account with corrupt metadata: %v", err)
	}
	if _, err := l.Post(ctx, book.Transfer{ID: "t2", Debit: "a", Credit: "b", Amount: 1}); err == nil {
		t.Error("posted to an account with corrupt metadata")
	}
}

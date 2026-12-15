package integration

import (
	"database/sql"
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

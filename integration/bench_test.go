//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/luminyra/book"
	"github.com/luminyra/cask"
)

// benchmarkSQL runs fn on tables of its own in a SQLite file and in
// PostgreSQL.
func benchmarkSQL(b *testing.B, tables []string, fn func(b *testing.B, db *cask.DB)) {
	for _, bc := range []struct {
		name, driver, dsn string
		dialect           cask.Dialect
	}{
		{"sqlite", "sqlite", "file:" + filepath.Join(b.TempDir(), "bench.sqlite") + "?_pragma=busy_timeout(5000)&_pragma=synchronous(0)", cask.SQLite},
		{"postgres", "pgx", os.Getenv("POSTGRES_DSN"), cask.Postgres},
	} {
		b.Run(bc.name, func(b *testing.B) {
			if bc.dsn == "" {
				b.Skip("set POSTGRES_DSN")
			}
			pool, err := sql.Open(bc.driver, bc.dsn)
			if err != nil {
				b.Fatal(err)
			}
			defer pool.Close()
			pool.SetMaxOpenConns(1)
			drop := func() {
				for _, table := range tables {
					if _, err := pool.ExecContext(context.WithoutCancel(b.Context()), "DROP TABLE IF EXISTS "+table); err != nil {
						b.Fatal(err)
					}
				}
			}
			drop()
			defer drop()
			db, err := cask.New(pool, cask.Config{Dialect: bc.dialect})
			if err != nil {
				b.Fatal(err)
			}
			fn(b, db)
		})
	}
}

func BenchmarkSQL(b *testing.B) {
	benchmarkSQL(b, []string{"book_accounts", "book_transfers", "book_entries"}, func(b *testing.B, db *cask.DB) {
		ctx := b.Context()
		l, err := book.New(db, book.Config{})
		if err != nil {
			b.Fatal(err)
		}
		if err := l.CreateTables(ctx); err != nil {
			b.Fatal(err)
		}
		for _, a := range []book.Account{{ID: "cash", Currency: "USD", Normal: book.Debit}, {ID: "sales", Currency: "USD", Normal: book.Credit}} {
			if _, err := l.Open(ctx, a); err != nil {
				b.Fatal(err)
			}
		}
		n := 0
		post := func(b *testing.B) {
			n++
			if _, err := l.Post(ctx, book.Transfer{ID: fmt.Sprint("t", n), Debit: "cash", Credit: "sales", Amount: 1, Metadata: map[string]string{"order": "1"}}); err != nil {
				b.Fatal(err)
			}
		}
		for range 200 {
			post(b)
		}
		b.Run("account", func(b *testing.B) {
			for b.Loop() {
				if _, err := l.Account(ctx, "cash"); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("transfer", func(b *testing.B) {
			for b.Loop() {
				if _, err := l.Transfer(ctx, "t7"); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("entries100", func(b *testing.B) {
			for b.Loop() {
				if got, err := l.Entries(ctx, "cash", book.Page{Limit: 100}); err != nil || len(got) != 100 {
					b.Fatal(len(got), err)
				}
			}
		})
		b.Run("post", func(b *testing.B) {
			for b.Loop() {
				post(b)
			}
		})
	})
}

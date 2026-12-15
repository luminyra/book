package integration

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/luminyra/book"
	"github.com/luminyra/cask"
)

// database opens one database for a test.
type database struct {
	open    func(t *testing.T) *sql.DB
	dialect cask.Dialect
	// prefix qualifies the tables, for a schema of the test's own.
	prefix func(t *testing.T, db *cask.DB) string
}

func (d database) cask(t *testing.T) *cask.DB {
	db, err := cask.New(d.open(t), cask.Config{Dialect: d.dialect})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// ledger returns a ledger on new tables.
func (d database) ledger(t *testing.T, cfg book.Config) *book.Ledger {
	db := d.cask(t)
	if d.prefix != nil {
		cfg.Prefix = d.prefix(t, db)
	}
	l, err := book.New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}
	return l
}

var errRollback = errors.New("roll back")

// testTransactions checks that the ledger joins the cask transaction of its
// context: transfers commit and roll back with the caller's change.
func testTransactions(t *testing.T, d database) {
	db := d.cask(t)
	cfg := book.Config{}
	if d.prefix != nil {
		cfg.Prefix = d.prefix(t, db)
	}
	l, err := book.New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := l.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "CREATE TABLE orders (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []book.Account{{ID: "cash", Currency: "USD", Normal: book.Debit}, {ID: "revenue", Currency: "USD", Normal: book.Credit}} {
		if _, err := l.Open(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	sale := func(id string) func(context.Context) error {
		return func(ctx context.Context) error {
			if _, err := db.Exec(ctx, "INSERT INTO orders (id) VALUES (@id)", cask.Args{"id": id}); err != nil {
				return err
			}
			_, err := l.Post(ctx, book.Transfer{ID: "sale:" + id, Debit: "cash", Credit: "revenue", Amount: 100})
			return err
		}
	}
	if err := db.Tx(ctx, func(ctx context.Context) error {
		if err := sale("1")(ctx); err != nil {
			return err
		}
		return errRollback
	}); !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
	if _, err := l.Transfer(ctx, "sale:1"); !errors.Is(err, book.ErrNotFound) {
		t.Fatalf("rolled back transfer: %v", err)
	}
	if err := db.Tx(ctx, sale("2")); err != nil {
		t.Fatal(err)
	}
	a, err := l.Account(ctx, "revenue")
	if err != nil || a.Balance() != 100 {
		t.Fatalf("revenue %+v, %v", a, err)
	}
	// A refused transfer fails the caller's transaction, which decides
	// what to roll back.
	err = db.Tx(ctx, func(ctx context.Context) error {
		_, err := l.Post(ctx, book.Transfer{ID: "bad", Debit: "cash", Credit: "missing", Amount: 1})
		return err
	})
	if !errors.Is(err, book.ErrNotFound) {
		t.Fatalf("refused transfer: %v", err)
	}
}

// testSetup checks New's arguments.
func testSetup(t *testing.T, d database) {
	if _, err := book.New(nil, book.Config{}); !errors.Is(err, book.ErrInvalid) {
		t.Fatalf("nil DB: %v", err)
	}
	db := d.cask(t)
	for _, prefix := range []string{"1book", "a.b.c", "bad-name", "x;"} {
		if _, err := book.New(db, book.Config{Prefix: prefix}); !errors.Is(err, book.ErrInvalid) {
			t.Fatalf("prefix %q: %v", prefix, err)
		}
	}
	mysqlish, err := cask.New(d.open(t), cask.Config{Dialect: cask.MySQL(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.New(mysqlish, book.Config{}); !errors.Is(err, book.ErrInvalid) {
		t.Fatalf("MySQL: %v", err)
	}
	l, err := book.New(db, book.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Schema()) != 5 {
		t.Fatalf("schema %v", l.Schema())
	}
	// Without tables, every call reports the database's error.
	ctx := t.Context()
	if _, err := l.Account(ctx, "a"); err == nil || errors.Is(err, book.ErrNotFound) {
		t.Fatalf("account without tables: %v", err)
	}
	if _, err := l.Transfer(ctx, "a"); err == nil || errors.Is(err, book.ErrNotFound) {
		t.Fatalf("transfer without tables: %v", err)
	}
	if _, err := l.Open(ctx, book.Account{ID: "a", Currency: "USD", Normal: book.Debit}); err == nil {
		t.Fatal("open without tables")
	}
	if _, err := l.Post(ctx, book.Transfer{ID: "t", Debit: "a", Credit: "b", Amount: 1}); err == nil {
		t.Fatal("post without tables")
	}
	if _, err := l.Expire(ctx, 0); err == nil {
		t.Fatal("expire without tables")
	}
	if _, err := l.Release(ctx, "h"); err == nil {
		t.Fatal("release without tables")
	}
	if _, err := l.Capture(ctx, book.Capture{ID: "c", HoldID: "h"}); err == nil {
		t.Fatal("capture without tables")
	}
	if err := book.NewMemory(book.Config{}).CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	if book.NewMemory(book.Config{}).Schema() != nil {
		t.Fatal("memory schema")
	}
}

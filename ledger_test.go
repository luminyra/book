package book_test

import (
	"testing"

	"github.com/luminyra/book"
	"github.com/luminyra/book/booktest"
)

func TestMemory(t *testing.T) {
	booktest.Run(t, booktest.Harness{New: func(t *testing.T, cfg book.Config) *book.Ledger { return book.NewMemory(cfg) }})
}

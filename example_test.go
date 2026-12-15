package book_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/luminyra/book"
)

// A customer tops up prepaid credit, a metered call holds an estimate and
// captures what it cost, and a spend beyond the balance is refused.
func Example() {
	ctx := context.Background()
	ledger := book.NewMemory(book.Config{})

	for _, a := range []book.Account{
		{ID: "assets:stripe", Currency: "USD", Normal: book.Debit},
		{ID: "customer:42:credit", Currency: "USD", Normal: book.Credit, NoOverdraft: true},
		{ID: "income:usage", Currency: "USD", Normal: book.Credit},
	} {
		if _, err := ledger.Open(ctx, a); err != nil {
			panic(err)
		}
	}

	// $10.00 paid through Stripe becomes the customer's credit. Posting the
	// same ID again, after a lost answer, records nothing new.
	topUp := book.Transfer{ID: "topup:pi_123", Debit: "assets:stripe", Credit: "customer:42:credit", Amount: 1000, Code: "topup"}
	for range 2 {
		if _, err := ledger.Post(ctx, topUp); err != nil {
			panic(err)
		}
	}

	// Hold $2.50 while a call runs, then capture the $1.75 it cost.
	_, err := ledger.Post(ctx, book.Transfer{ID: "hold:call-7", Debit: "customer:42:credit", Credit: "income:usage", Amount: 250, Hold: true, Timeout: 10 * time.Minute})
	if err != nil {
		panic(err)
	}
	credit, _ := ledger.Account(ctx, "customer:42:credit")
	fmt.Println("during the call:", credit.Balance(), "balance,", credit.Available(), "available")
	if _, err := ledger.Capture(ctx, book.Capture{ID: "usage:call-7", HoldID: "hold:call-7", Amount: 175, Code: "usage"}); err != nil {
		panic(err)
	}

	_, err = ledger.Post(ctx, book.Transfer{ID: "usage:call-8", Debit: "customer:42:credit", Credit: "income:usage", Amount: 900})
	fmt.Println("spend 900:", errors.Is(err, book.ErrInsufficientFunds))

	entries, _ := ledger.Entries(ctx, "customer:42:credit", book.Page{})
	for _, e := range entries {
		fmt.Printf("%-6s %+5d -> %d\n", e.Code, e.Change(book.Credit), e.Balance)
	}
	// Output:
	// during the call: 1000 balance, 750 available
	// spend 900: true
	// topup  +1000 -> 1000
	// usage   -175 -> 825
}

func BenchmarkPost(b *testing.B) {
	ctx := context.Background()
	ledger := book.NewMemory(book.Config{})
	for _, a := range []book.Account{{ID: "a", Currency: "USD", Normal: book.Debit}, {ID: "b", Currency: "USD", Normal: book.Credit}} {
		if _, err := ledger.Open(ctx, a); err != nil {
			b.Fatal(err)
		}
	}
	i := 0
	for b.Loop() {
		i++
		if _, err := ledger.Post(ctx, book.Transfer{ID: strconv.Itoa(i), Debit: "a", Credit: "b", Amount: 1}); err != nil {
			b.Fatal(err)
		}
	}
}

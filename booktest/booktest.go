// Package booktest checks that a book.Ledger keeps the guarantees of
// github.com/luminyra/book: balanced, idempotent transfers, atomic batches,
// accounts that never overdraw, holds that close once, and statements with
// running balances, also under concurrent use. book runs it against its
// memory ledger, SQLite and PostgreSQL.
package booktest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/book"
)

// Harness supplies the ledgers under test.
type Harness struct {
	// New returns a ledger on empty tables with cfg.
	New func(t *testing.T, cfg book.Config) *book.Ledger
	// Concurrency is how many goroutines the concurrency tests run. Zero
	// means 16.
	Concurrency int
}

// Clock is a manual clock for Config.Now.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a clock at a fixed instant.
func NewClock() *Clock { return &Clock{now: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)} }

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Run runs the suite.
func Run(t *testing.T, h Harness) {
	tests := []struct {
		name string
		fn   func(*testing.T, Harness)
	}{
		{"Open", testOpen},
		{"Post", testPost},
		{"Idempotent", testIdempotent},
		{"Batch", testBatch},
		{"Refusals", testRefusals},
		{"NoOverdraft", testNoOverdraft},
		{"Hold", testHold},
		{"Release", testRelease},
		{"Expire", testExpire},
		{"Entries", testEntries},
		{"Overflow", testOverflow},
		{"ConcurrentSpend", testConcurrentSpend},
		{"ConcurrentRetry", testConcurrentRetry},
		{"ConcurrentHolds", testConcurrentHolds},
		{"Balanced", testBalanced},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.fn(t, h) })
	}
}

type fixture struct {
	t     *testing.T
	l     *book.Ledger
	clock *Clock
	ctx   context.Context
}

func setup(t *testing.T, h Harness) *fixture {
	clock := NewClock()
	return &fixture{t: t, l: h.New(t, book.Config{Now: clock.Now}), clock: clock, ctx: t.Context()}
}

func (f *fixture) open(id, currency string, normal book.Side, noOverdraft bool) book.Account {
	f.t.Helper()
	a, err := f.l.Open(f.ctx, book.Account{ID: id, Currency: currency, Normal: normal, NoOverdraft: noOverdraft})
	if err != nil {
		f.t.Fatalf("open %s: %v", id, err)
	}
	return a
}

// openStandard opens the accounts of a small credit business: money at the
// payment provider, a customer's prepaid credit and revenue.
func (f *fixture) openStandard() {
	f.open("cash", "USD", book.Debit, false)
	f.open("credit:alice", "USD", book.Credit, true)
	f.open("revenue", "USD", book.Credit, false)
	f.open("eur", "EUR", book.Debit, false)
}

func (f *fixture) post(ts ...book.Transfer) []book.Transfer {
	f.t.Helper()
	out, err := f.l.Post(f.ctx, ts...)
	if err != nil {
		f.t.Fatalf("post: %v", err)
	}
	return out
}

func (f *fixture) account(id string) book.Account {
	f.t.Helper()
	a, err := f.l.Account(f.ctx, id)
	if err != nil {
		f.t.Fatalf("account %s: %v", id, err)
	}
	return a
}

func (f *fixture) balance(id string, balance, available int64) {
	f.t.Helper()
	a := f.account(id)
	if a.Balance() != balance || a.Available() != available {
		f.t.Fatalf("%s: balance %d available %d, want %d and %d", id, a.Balance(), a.Available(), balance, available)
	}
}

func is(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func testOpen(t *testing.T, h Harness) {
	f := setup(t, h)
	a := f.open("cash", "USD", book.Debit, false)
	if a.ID != "cash" || a.Currency != "USD" || a.Normal != book.Debit || a.Balance() != 0 || !a.CreatedAt.Equal(f.clock.Now()) {
		t.Fatalf("opened %+v", a)
	}
	f.clock.Advance(time.Minute)
	again, err := f.l.Open(f.ctx, book.Account{ID: "cash", Currency: "USD", Normal: book.Debit})
	if err != nil || !again.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("reopen: %+v, %v", again, err)
	}
	withMeta, err := f.l.Open(f.ctx, book.Account{ID: "m", Currency: "CREDITS", Normal: book.Credit, Metadata: map[string]string{"owner": "alice"}})
	if err != nil || withMeta.Metadata["owner"] != "alice" {
		t.Fatalf("open with metadata: %+v, %v", withMeta, err)
	}
	if got := f.account("m"); got.Metadata["owner"] != "alice" || got.Currency != "CREDITS" {
		t.Fatalf("read %+v", got)
	}
	for _, a := range []book.Account{
		{ID: "cash", Currency: "EUR", Normal: book.Debit},
		{ID: "cash", Currency: "USD", Normal: book.Credit},
		{ID: "cash", Currency: "USD", Normal: book.Debit, NoOverdraft: true},
		{ID: "m", Currency: "CREDITS", Normal: book.Credit},
	} {
		_, err := f.l.Open(f.ctx, a)
		is(t, err, book.ErrConflict)
	}
	for _, a := range []book.Account{
		{ID: "", Currency: "USD", Normal: book.Debit},
		{ID: "a b", Currency: "USD", Normal: book.Debit},
		{ID: "x", Currency: "usd", Normal: book.Debit},
		{ID: "x", Currency: "USD"},
		{ID: "x", Currency: "USD", Normal: book.Debit, DebitsPosted: 1},
		{ID: "x", Currency: "USD", Normal: book.Debit, Metadata: map[string]string{"": "v"}},
	} {
		_, err := f.l.Open(f.ctx, a)
		is(t, err, book.ErrInvalid)
	}
	_, err = f.l.Account(f.ctx, "missing")
	is(t, err, book.ErrNotFound)
}

func testPost(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	out := f.post(book.Transfer{ID: "topup:1", Debit: "cash", Credit: "credit:alice", Amount: 1000, Code: "topup",
		Metadata: map[string]string{"payment": "pi_1"}})
	tr := out[0]
	if tr.Seq == 0 || tr.State != book.Posted || tr.Currency != "USD" || tr.Code != "topup" || !tr.CreatedAt.Equal(f.clock.Now()) {
		t.Fatalf("posted %+v", tr)
	}
	f.balance("cash", 1000, 1000)
	f.balance("credit:alice", 1000, 1000)
	got, err := f.l.Transfer(f.ctx, "topup:1")
	if err != nil || got.Seq != tr.Seq || got.Metadata["payment"] != "pi_1" || got.Hold {
		t.Fatalf("read %+v, %v", got, err)
	}
	f.post(book.Transfer{ID: "spend:1", Debit: "credit:alice", Credit: "revenue", Amount: 300, Currency: "USD"})
	f.balance("credit:alice", 700, 700)
	f.balance("revenue", 300, 300)
	a := f.account("credit:alice")
	if a.CreditsPosted != 1000 || a.DebitsPosted != 300 || a.Held() != 0 {
		t.Fatalf("totals %+v", a)
	}
	_, err = f.l.Transfer(f.ctx, "missing")
	is(t, err, book.ErrNotFound)
}

func testIdempotent(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	tr := book.Transfer{ID: "t", Debit: "cash", Credit: "revenue", Amount: 500, Code: "sale", Metadata: map[string]string{"k": "v"}}
	first := f.post(tr)[0]
	f.clock.Advance(time.Second)
	again := f.post(tr)[0]
	if again.Seq != first.Seq || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("replay %+v, first %+v", again, first)
	}
	f.balance("cash", 500, 500)
	for _, changed := range []book.Transfer{
		{ID: "t", Debit: "cash", Credit: "revenue", Amount: 501, Code: "sale", Metadata: map[string]string{"k": "v"}},
		{ID: "t", Debit: "cash", Credit: "credit:alice", Amount: 500, Code: "sale", Metadata: map[string]string{"k": "v"}},
		{ID: "t", Debit: "cash", Credit: "revenue", Amount: 500, Code: "other", Metadata: map[string]string{"k": "v"}},
		{ID: "t", Debit: "cash", Credit: "revenue", Amount: 500, Code: "sale"},
		{ID: "t", Debit: "cash", Credit: "revenue", Amount: 500, Code: "sale", Metadata: map[string]string{"k": "v"}, Hold: true},
		{ID: "t", Debit: "cash", Credit: "revenue", Amount: 500, Code: "sale", Metadata: map[string]string{"k": "v"}, Currency: "EUR"},
	} {
		_, err := f.l.Post(f.ctx, changed)
		is(t, err, book.ErrConflict)
	}
	// A batch replays the transfers it recorded and records the new ones.
	out := f.post(tr, book.Transfer{ID: "t2", Debit: "cash", Credit: "revenue", Amount: 1})
	if out[0].Seq != first.Seq || out[1].Seq <= first.Seq {
		t.Fatalf("batch %+v", out)
	}
	f.balance("revenue", 501, 501)
}

func testBatch(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: 100})
	// The second transfer sees the balance the first left, and fails, so
	// neither is recorded.
	_, err := f.l.Post(f.ctx,
		book.Transfer{ID: "a", Debit: "credit:alice", Credit: "revenue", Amount: 60},
		book.Transfer{ID: "b", Debit: "credit:alice", Credit: "revenue", Amount: 60},
	)
	is(t, err, book.ErrInsufficientFunds)
	f.balance("credit:alice", 100, 100)
	_, err = f.l.Transfer(f.ctx, "a")
	is(t, err, book.ErrNotFound)
	out := f.post(
		book.Transfer{ID: "a", Debit: "credit:alice", Credit: "revenue", Amount: 60},
		book.Transfer{ID: "b", Debit: "credit:alice", Credit: "revenue", Amount: 40},
	)
	if len(out) != 2 || out[0].Seq >= out[1].Seq {
		t.Fatalf("batch %+v", out)
	}
	f.balance("credit:alice", 0, 0)
	_, err = f.l.Post(f.ctx)
	is(t, err, book.ErrInvalid)
	_, err = f.l.Post(f.ctx, book.Transfer{ID: "x", Debit: "cash", Credit: "revenue", Amount: 1}, book.Transfer{ID: "x", Debit: "cash", Credit: "revenue", Amount: 1})
	is(t, err, book.ErrInvalid)
}

func testRefusals(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	cases := []struct {
		tr   book.Transfer
		want error
	}{
		{book.Transfer{ID: "1", Debit: "cash", Credit: "nobody", Amount: 1}, book.ErrNotFound},
		{book.Transfer{ID: "1", Debit: "nobody", Credit: "cash", Amount: 1}, book.ErrNotFound},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "eur", Amount: 1}, book.ErrCurrency},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Currency: "EUR"}, book.ErrCurrency},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "cash", Amount: 1}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 0}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: -5}, book.ErrInvalid},
		{book.Transfer{ID: "", Debit: "cash", Credit: "revenue", Amount: 1}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "", Credit: "revenue", Amount: 1}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "", Amount: 1}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Currency: "us"}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Timeout: time.Second}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Hold: true, Timeout: -time.Second}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Code: string(make([]byte, 65))}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Seq: 3}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Metadata: map[string]string{"k": string(make([]byte, 513))}}, book.ErrInvalid},
		// PostgreSQL refuses NUL and invalid UTF-8: every ledger rejects them.
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Code: "a\x00b"}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Code: "\xff"}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Code: "a\nb"}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Metadata: map[string]string{"k": "a\x00b"}}, book.ErrInvalid},
		{book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: 1, Metadata: map[string]string{"k\x00": "v"}}, book.ErrInvalid},
	}
	for i, c := range cases {
		_, err := f.l.Post(f.ctx, c.tr)
		if !errors.Is(err, c.want) {
			t.Errorf("case %d: %v, want %v", i, err, c.want)
		}
	}
	f.balance("cash", 0, 0)
}

func testNoOverdraft(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	// A debit-normal account that may not overdraw refuses credits beyond
	// its balance, as a bank account in the ledger would.
	f.open("bank", "USD", book.Debit, true)
	_, err := f.l.Post(f.ctx, book.Transfer{ID: "1", Debit: "credit:alice", Credit: "revenue", Amount: 1})
	is(t, err, book.ErrInsufficientFunds)
	_, err = f.l.Post(f.ctx, book.Transfer{ID: "2", Debit: "cash", Credit: "bank", Amount: 1})
	is(t, err, book.ErrInsufficientFunds)
	f.post(book.Transfer{ID: "3", Debit: "bank", Credit: "credit:alice", Amount: 10})
	f.post(book.Transfer{ID: "4", Debit: "cash", Credit: "bank", Amount: 10})
	f.balance("bank", 0, 0)
	f.post(book.Transfer{ID: "5", Debit: "credit:alice", Credit: "revenue", Amount: 10})
	f.balance("credit:alice", 0, 0)
	// Accounts without NoOverdraft go negative.
	f.post(book.Transfer{ID: "6", Debit: "revenue", Credit: "cash", Amount: 50})
	f.balance("cash", -40, -40)
	f.balance("revenue", -40, -40)
}

func testHold(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: 1000})
	hold := f.post(book.Transfer{ID: "hold:1", Debit: "credit:alice", Credit: "revenue", Amount: 400, Hold: true, Timeout: time.Hour, Code: "call"})[0]
	if hold.State != book.Pending || !hold.Hold || !hold.ExpiresAt.Equal(f.clock.Now().Add(time.Hour)) || hold.Timeout != time.Hour {
		t.Fatalf("hold %+v", hold)
	}
	f.balance("credit:alice", 1000, 600)
	f.balance("revenue", 0, 0)
	if a := f.account("revenue"); a.CreditsPending != 400 || a.Held() != 0 {
		t.Fatalf("revenue %+v", a)
	}
	// The hold counts against what else can be spent.
	_, err := f.l.Post(f.ctx, book.Transfer{ID: "big", Debit: "credit:alice", Credit: "revenue", Amount: 601})
	is(t, err, book.ErrInsufficientFunds)
	_, err = f.l.Post(f.ctx, book.Transfer{ID: "hold:big", Debit: "credit:alice", Credit: "revenue", Amount: 601, Hold: true})
	is(t, err, book.ErrInsufficientFunds)
	// Expiry times are kept to the microsecond, as the hold reads back.
	fine := f.post(book.Transfer{ID: "hold:fine", Debit: "credit:alice", Credit: "revenue", Amount: 1, Hold: true, Timeout: time.Minute + 1500*time.Nanosecond})[0]
	if read, err := f.l.Transfer(f.ctx, "hold:fine"); err != nil || !read.ExpiresAt.Equal(fine.ExpiresAt) || fine.ExpiresAt.Nanosecond()%1000 != 0 {
		t.Fatalf("hold expires at %v, reads back %v, %v", fine.ExpiresAt, read.ExpiresAt, err)
	}
	if _, err := f.l.Release(f.ctx, "hold:fine"); err != nil {
		t.Fatal(err)
	}
	// A replayed hold returns the recorded one.
	again := f.post(book.Transfer{ID: "hold:1", Debit: "credit:alice", Credit: "revenue", Amount: 400, Hold: true, Timeout: time.Hour, Code: "call"})[0]
	if again.Seq != hold.Seq {
		t.Fatalf("replayed hold %+v", again)
	}

	f.clock.Advance(time.Minute)
	_, err = f.l.Capture(f.ctx, book.Capture{ID: "capture:1", HoldID: "hold:1", Amount: 401})
	is(t, err, book.ErrInvalid)
	capture, err := f.l.Capture(f.ctx, book.Capture{ID: "capture:1", HoldID: "hold:1", Amount: 250, Metadata: map[string]string{"tokens": "1200"}})
	if err != nil {
		t.Fatal(err)
	}
	if capture.State != book.Posted || capture.HoldID != "hold:1" || capture.Amount != 250 || capture.Code != "call" ||
		capture.Debit != "credit:alice" || capture.Credit != "revenue" || capture.Currency != "USD" || capture.Hold {
		t.Fatalf("capture %+v", capture)
	}
	f.balance("credit:alice", 750, 750)
	f.balance("revenue", 250, 250)
	if a := f.account("revenue"); a.CreditsPending != 0 {
		t.Fatalf("revenue pending %+v", a)
	}
	closed, err := f.l.Transfer(f.ctx, "hold:1")
	if err != nil || closed.State != book.Captured || closed.CapturedAmount != 250 || !closed.ClosedAt.Equal(f.clock.Now()) {
		t.Fatalf("captured hold %+v, %v", closed, err)
	}
	// A repeated capture returns the recorded one; a different one
	// conflicts; another capture of the hold finds it closed.
	replay, err := f.l.Capture(f.ctx, book.Capture{ID: "capture:1", HoldID: "hold:1", Amount: 250, Metadata: map[string]string{"tokens": "1200"}})
	if err != nil || replay.Seq != capture.Seq {
		t.Fatalf("replayed capture %+v, %v", replay, err)
	}
	for _, c := range []book.Capture{
		{ID: "capture:1", HoldID: "hold:1", Amount: 251, Metadata: map[string]string{"tokens": "1200"}},
		{ID: "capture:1", HoldID: "hold:2", Metadata: map[string]string{"tokens": "1200"}},
		{ID: "capture:1", HoldID: "hold:1", Code: "x", Metadata: map[string]string{"tokens": "1200"}},
		{ID: "capture:1", HoldID: "hold:1"},
		{ID: "topup", HoldID: "hold:1"},
	} {
		_, err := f.l.Capture(f.ctx, c)
		is(t, err, book.ErrConflict)
	}
	_, err = f.l.Capture(f.ctx, book.Capture{ID: "capture:2", HoldID: "hold:1"})
	is(t, err, book.ErrHoldClosed)
	_, err = f.l.Capture(f.ctx, book.Capture{ID: "capture:3", HoldID: "missing"})
	is(t, err, book.ErrNotFound)
	_, err = f.l.Capture(f.ctx, book.Capture{ID: "capture:3", HoldID: "topup"})
	is(t, err, book.ErrInvalid)
	for _, c := range []book.Capture{
		{ID: "", HoldID: "hold:1"},
		{ID: "c", HoldID: ""},
		{ID: "c", HoldID: "c"},
		{ID: "c", HoldID: "hold:1", Amount: -1},
		{ID: "c", HoldID: "hold:1", Code: string(make([]byte, 65))},
		{ID: "c", HoldID: "hold:1", Metadata: map[string]string{"": ""}},
	} {
		_, err := f.l.Capture(f.ctx, c)
		is(t, err, book.ErrInvalid)
	}

	// A full capture takes the whole hold, with its own code.
	f.post(book.Transfer{ID: "hold:2", Debit: "credit:alice", Credit: "revenue", Amount: 100, Hold: true})
	full, err := f.l.Capture(f.ctx, book.Capture{ID: "capture:full", HoldID: "hold:2", Code: "flat"})
	if err != nil || full.Amount != 100 || full.Code != "flat" {
		t.Fatalf("full capture %+v, %v", full, err)
	}
	f.balance("credit:alice", 650, 650)
}

func testRelease(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: 100})
	f.post(book.Transfer{ID: "hold", Debit: "credit:alice", Credit: "revenue", Amount: 70, Hold: true})
	f.balance("credit:alice", 100, 30)
	f.clock.Advance(time.Second)
	released, err := f.l.Release(f.ctx, "hold")
	if err != nil || released.State != book.Released || !released.ClosedAt.Equal(f.clock.Now()) {
		t.Fatalf("release %+v, %v", released, err)
	}
	f.balance("credit:alice", 100, 100)
	if a := f.account("revenue"); a.CreditsPending != 0 {
		t.Fatalf("revenue %+v", a)
	}
	again, err := f.l.Release(f.ctx, "hold")
	if err != nil || again.State != book.Released || !again.ClosedAt.Equal(released.ClosedAt) {
		t.Fatalf("release again %+v, %v", again, err)
	}
	f.balance("credit:alice", 100, 100)
	_, err = f.l.Capture(f.ctx, book.Capture{ID: "c", HoldID: "hold"})
	is(t, err, book.ErrHoldClosed)

	f.post(book.Transfer{ID: "hold:2", Debit: "credit:alice", Credit: "revenue", Amount: 10, Hold: true})
	if _, err := f.l.Capture(f.ctx, book.Capture{ID: "c2", HoldID: "hold:2"}); err != nil {
		t.Fatal(err)
	}
	_, err = f.l.Release(f.ctx, "hold:2")
	is(t, err, book.ErrHoldClosed)
	_, err = f.l.Release(f.ctx, "missing")
	is(t, err, book.ErrNotFound)
	_, err = f.l.Release(f.ctx, "topup")
	is(t, err, book.ErrInvalid)
	_, err = f.l.Release(f.ctx, "")
	is(t, err, book.ErrInvalid)
}

func testExpire(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: 100})
	f.post(
		book.Transfer{ID: "short", Debit: "credit:alice", Credit: "revenue", Amount: 10, Hold: true, Timeout: time.Minute},
		book.Transfer{ID: "long", Debit: "credit:alice", Credit: "revenue", Amount: 20, Hold: true, Timeout: time.Hour},
		book.Transfer{ID: "forever", Debit: "credit:alice", Credit: "revenue", Amount: 30, Hold: true},
		book.Transfer{ID: "later", Debit: "credit:alice", Credit: "revenue", Amount: 5, Hold: true, Timeout: 2 * time.Minute},
	)
	if n, err := f.l.Expire(f.ctx, 0); err != nil || n != 0 {
		t.Fatalf("expire early: %d, %v", n, err)
	}
	f.clock.Advance(time.Minute)
	// Past its expiry, a hold can no longer be captured, but counts until
	// Expire releases it.
	_, err := f.l.Capture(f.ctx, book.Capture{ID: "c", HoldID: "short"})
	is(t, err, book.ErrHoldClosed)
	f.balance("credit:alice", 100, 35)
	f.clock.Advance(time.Minute)
	if n, err := f.l.Expire(f.ctx, 1); err != nil || n != 1 {
		t.Fatalf("expire one: %d, %v", n, err)
	}
	if tr, _ := f.l.Transfer(f.ctx, "short"); tr.State != book.Expired || !tr.ClosedAt.Equal(f.clock.Now()) {
		t.Fatalf("short %+v", tr)
	}
	if n, err := f.l.Expire(f.ctx, 0); err != nil || n != 1 {
		t.Fatalf("expire rest: %d, %v", n, err)
	}
	f.balance("credit:alice", 100, 50)
	if tr, _ := f.l.Transfer(f.ctx, "long"); tr.State != book.Pending {
		t.Fatalf("long %+v", tr)
	}
	released, err := f.l.Release(f.ctx, "short")
	if err != nil || released.State != book.Expired {
		t.Fatalf("release expired %+v, %v", released, err)
	}
	_, err = f.l.Expire(f.ctx, -1)
	is(t, err, book.ErrInvalid)
	f.clock.Advance(24 * time.Hour)
	if n, err := f.l.Expire(f.ctx, 0); err != nil || n != 1 {
		t.Fatalf("expire long: %d, %v", n, err)
	}
	f.balance("credit:alice", 100, 70)
}

func testEntries(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "t1", Debit: "cash", Credit: "credit:alice", Amount: 100, Code: "topup"})
	f.post(book.Transfer{ID: "t2", Debit: "credit:alice", Credit: "revenue", Amount: 30, Code: "spend"})
	f.post(book.Transfer{ID: "h", Debit: "credit:alice", Credit: "revenue", Amount: 20, Hold: true})
	f.post(book.Transfer{ID: "t3", Debit: "credit:alice", Credit: "revenue", Amount: 5, Code: "spend"})
	if _, err := f.l.Capture(f.ctx, book.Capture{ID: "c", HoldID: "h", Amount: 15, Code: "metered"}); err != nil {
		t.Fatal(err)
	}
	all, err := f.l.Entries(f.ctx, "credit:alice", book.Page{})
	if err != nil {
		t.Fatal(err)
	}
	type line struct {
		transfer string
		side     book.Side
		amount   int64
		balance  int64
		code     string
	}
	want := []line{{"t1", book.Credit, 100, 100, "topup"}, {"t2", book.Debit, 30, 70, "spend"}, {"t3", book.Debit, 5, 65, "spend"}, {"c", book.Debit, 15, 50, "metered"}}
	if len(all) != len(want) {
		t.Fatalf("entries %+v", all)
	}
	for i, e := range all {
		got := line{e.Transfer, e.Side, e.Amount, e.Balance, e.Code}
		if got != want[i] || e.Account != "credit:alice" || e.CreatedAt.IsZero() || i > 0 && e.Seq <= all[i-1].Seq {
			t.Fatalf("entry %d: %+v, want %+v", i, e, want[i])
		}
	}
	if all[0].Change(book.Credit) != 100 || all[1].Change(book.Credit) != -30 {
		t.Fatalf("changes %d %d", all[0].Change(book.Credit), all[1].Change(book.Credit))
	}
	page, err := f.l.Entries(f.ctx, "credit:alice", book.Page{After: all[1].Seq, Limit: 1})
	if err != nil || len(page) != 1 || page[0].Transfer != "t3" {
		t.Fatalf("page %+v, %v", page, err)
	}
	newest, err := f.l.Entries(f.ctx, "credit:alice", book.Page{Newest: true, Limit: 2})
	if err != nil || len(newest) != 2 || newest[0].Transfer != "c" || newest[1].Transfer != "t3" {
		t.Fatalf("newest %+v, %v", newest, err)
	}
	older, err := f.l.Entries(f.ctx, "credit:alice", book.Page{Newest: true, After: newest[1].Seq})
	if err != nil || len(older) != 2 || older[0].Transfer != "t2" || older[1].Transfer != "t1" {
		t.Fatalf("older %+v, %v", older, err)
	}
	cash, err := f.l.Entries(f.ctx, "cash", book.Page{})
	if err != nil || len(cash) != 1 || cash[0].Side != book.Debit || cash[0].Balance != 100 {
		t.Fatalf("cash %+v, %v", cash, err)
	}
	empty, err := f.l.Entries(f.ctx, "eur", book.Page{})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty %#v, %v", empty, err)
	}
	_, err = f.l.Entries(f.ctx, "missing", book.Page{})
	is(t, err, book.ErrNotFound)
	for _, p := range []book.Page{{Limit: -1}, {Limit: 1001}, {After: -1}} {
		_, err := f.l.Entries(f.ctx, "cash", p)
		is(t, err, book.ErrInvalid)
	}
}

func testOverflow(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	const max = int64(1<<63 - 1)
	f.post(book.Transfer{ID: "1", Debit: "cash", Credit: "revenue", Amount: max})
	_, err := f.l.Post(f.ctx, book.Transfer{ID: "2", Debit: "cash", Credit: "credit:alice", Amount: 1})
	is(t, err, book.ErrOverflow)
	_, err = f.l.Post(f.ctx, book.Transfer{ID: "3", Debit: "credit:alice", Credit: "revenue", Amount: 1, Hold: true})
	is(t, err, book.ErrInsufficientFunds)
	_, err = f.l.Post(f.ctx, book.Transfer{ID: "4", Debit: "credit:alice", Credit: "revenue", Amount: max})
	is(t, err, book.ErrOverflow)
	f.balance("revenue", max, max)
}

func testConcurrentSpend(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	n := concurrency(h)
	const funded = 5
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: funded})
	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, err := f.l.Post(f.ctx, book.Transfer{ID: fmt.Sprintf("spend:%d", i), Debit: "credit:alice", Credit: "revenue", Amount: 1})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, book.ErrInsufficientFunds):
				refused.Add(1)
			default:
				t.Errorf("spend %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	if int(ok.Load()) != min(n, funded) || int(refused.Load()) != n-min(n, funded) {
		t.Fatalf("%d spent, %d refused", ok.Load(), refused.Load())
	}
	f.balance("credit:alice", funded-int64(ok.Load()), funded-int64(ok.Load()))
	f.balance("revenue", int64(ok.Load()), int64(ok.Load()))
}

func testConcurrentRetry(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	n := concurrency(h)
	var wg sync.WaitGroup
	seqs := make([]int64, n)
	for i := range n {
		wg.Go(func() {
			out, err := f.l.Post(f.ctx, book.Transfer{ID: "once", Debit: "cash", Credit: "revenue", Amount: 7})
			if err != nil {
				t.Errorf("post %d: %v", i, err)
				return
			}
			seqs[i] = out[0].Seq
		})
	}
	wg.Wait()
	if slices.Min(seqs) != slices.Max(seqs) {
		t.Fatalf("one transfer recorded with several seqs: %v", seqs)
	}
	f.balance("revenue", 7, 7)
	entries, err := f.l.Entries(f.ctx, "revenue", book.Page{})
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
}

func testConcurrentHolds(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	n := concurrency(h)
	f.post(book.Transfer{ID: "topup", Debit: "cash", Credit: "credit:alice", Amount: int64(n) * 10})
	for i := range n {
		f.post(book.Transfer{ID: fmt.Sprintf("hold:%d", i), Debit: "credit:alice", Credit: "revenue", Amount: 10, Hold: true})
	}
	f.balance("credit:alice", int64(n)*10, 0)
	// Each hold is captured or released by two racing callers; exactly one
	// of them closes it.
	var captured, released atomic.Int64
	var wg sync.WaitGroup
	for i := range n {
		hold := fmt.Sprintf("hold:%d", i)
		wg.Go(func() {
			if _, err := f.l.Capture(f.ctx, book.Capture{ID: "capture:" + hold, HoldID: hold, Amount: 4}); err == nil {
				captured.Add(4)
			} else if !errors.Is(err, book.ErrHoldClosed) {
				t.Errorf("capture %s: %v", hold, err)
			}
		})
		wg.Go(func() {
			if tr, err := f.l.Release(f.ctx, hold); err == nil && tr.State == book.Released {
				released.Add(10)
			} else if err != nil && !errors.Is(err, book.ErrHoldClosed) {
				t.Errorf("release %s: %v", hold, err)
			}
		})
	}
	wg.Wait()
	if captured.Load()/4+released.Load()/10 != int64(n) {
		t.Fatalf("%d captured, %d released of %d holds", captured.Load()/4, released.Load()/10, n)
	}
	want := int64(n)*10 - captured.Load()
	f.balance("credit:alice", want, want)
	f.balance("revenue", captured.Load(), captured.Load())
}

// testBalanced checks that debits equal credits across all accounts after
// a mix of operations.
func testBalanced(t *testing.T, h Harness) {
	f := setup(t, h)
	f.openStandard()
	f.post(book.Transfer{ID: "1", Debit: "cash", Credit: "credit:alice", Amount: 900})
	f.post(book.Transfer{ID: "2", Debit: "credit:alice", Credit: "revenue", Amount: 100, Hold: true})
	f.post(book.Transfer{ID: "3", Debit: "credit:alice", Credit: "revenue", Amount: 200})
	if _, err := f.l.Capture(f.ctx, book.Capture{ID: "4", HoldID: "2", Amount: 60}); err != nil {
		t.Fatal(err)
	}
	f.post(book.Transfer{ID: "5", Debit: "revenue", Credit: "cash", Amount: 50, Code: "refund"})
	var debits, credits, pending int64
	for _, id := range []string{"cash", "credit:alice", "revenue"} {
		a := f.account(id)
		debits += a.DebitsPosted
		credits += a.CreditsPosted
		pending += a.DebitsPending + a.CreditsPending
	}
	if debits != credits || pending != 0 {
		t.Fatalf("debits %d, credits %d, pending %d", debits, credits, pending)
	}
}

func concurrency(h Harness) int {
	if h.Concurrency > 0 {
		return h.Concurrency
	}
	return 16
}

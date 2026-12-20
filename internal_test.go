package book

import (
	"context"
	"errors"
	"math"
	"strconv"
	"testing"
	"time"
)

func TestSide(t *testing.T) {
	for s, want := range map[Side]string{Debit: "debit", Credit: "credit", 7: "side(7)"} {
		if s.String() != want {
			t.Errorf("%d: %s", s, s.String())
		}
	}
}

func TestFlagArgument(t *testing.T) {
	if (&sqlStore{postgres: true}).flagArg(true) != true {
		t.Fatal("postgres flag")
	}
	lite := &sqlStore{}
	if lite.flagArg(true) != 1 || lite.flagArg(false) != 0 {
		t.Fatal("sqlite flags")
	}
}

func TestScanErrors(t *testing.T) {
	if _, err := decodeMetadata([]byte("[1]")); err == nil {
		t.Fatal("bad metadata decoded")
	}
}

func TestMetadataLimits(t *testing.T) {
	big := map[string]string{}
	for i := range 33 {
		big[strconv.Itoa(i)] = ""
	}
	for _, m := range []map[string]string{big, {string(make([]byte, 65)): ""}, {"k": "\xff"}} {
		if err := validMetadata("x", m); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
	}
}

func TestAvailableDoesNotWrap(t *testing.T) {
	a := Account{Normal: Debit, CreditsPosted: math.MaxInt64, CreditsPending: math.MaxInt64}
	if got := a.Available(); got != math.MinInt64 {
		t.Fatalf("Available = %d, want MinInt64", got)
	}
	a = Account{Normal: Credit, CreditsPosted: 10, DebitsPending: 4}
	if got := a.Available(); got != 6 {
		t.Fatalf("Available = %d, want 6", got)
	}
}

func TestMemoryCanceled(t *testing.T) {
	l := NewMemory(Config{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Open(ctx, Account{ID: "a", Currency: "USD", Normal: Debit}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Account(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Transfer(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Expire(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	m := l.store.(*memory)
	if _, err := m.entries(ctx, "a", 0, 1, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// failingWriter fails the write named fail, to reach the error paths that
// a database failure takes.
type failingWriter struct {
	writer
	fail string
}

var errWrite = errors.New("write failed")

func (w failingWriter) lockAccounts(ids []string) (map[string]Account, error) {
	if w.fail == "lockAccounts" {
		return nil, errWrite
	}
	return w.writer.lockAccounts(ids)
}

func (w failingWriter) lockTransfer(id string) (Transfer, bool, error) {
	if w.fail == "lockTransfer" {
		return Transfer{}, false, errWrite
	}
	return w.writer.lockTransfer(id)
}

func (w failingWriter) insertTransfer(t Transfer) (Transfer, error) {
	if w.fail == "insertTransfer" {
		return Transfer{}, errWrite
	}
	return w.writer.insertTransfer(t)
}

func (w failingWriter) closeHold(t Transfer) error {
	if w.fail == "closeHold" {
		return errWrite
	}
	return w.writer.closeHold(t)
}

func (w failingWriter) saveTotals(a Account) error {
	if w.fail == "saveTotals" {
		return errWrite
	}
	return w.writer.saveTotals(a)
}

func (w failingWriter) insertEntry(e Entry) error {
	if w.fail == "insertEntry" {
		return errWrite
	}
	return w.writer.insertEntry(e)
}

func (w failingWriter) createAccount(a Account) (Account, error) {
	if w.fail == "createAccount" {
		return Account{}, errWrite
	}
	return w.writer.createAccount(a)
}

type failingStore struct {
	*memory
	fail string
}

func (s *failingStore) update(ctx context.Context, fn func(w writer) error) error {
	return s.memory.update(ctx, func(w writer) error { return fn(failingWriter{w, s.fail}) })
}

func TestWriteFailures(t *testing.T) {
	ops := map[string]func(l *Ledger) error{
		"open": func(l *Ledger) error {
			_, err := l.Open(t.Context(), Account{ID: "z", Currency: "USD", Normal: Debit})
			return err
		},
		"post": func(l *Ledger) error {
			_, err := l.Post(t.Context(), Transfer{ID: "t", Debit: "cash", Credit: "revenue", Amount: 1})
			return err
		},
		"capture": func(l *Ledger) error {
			_, err := l.Capture(t.Context(), Capture{ID: "c", HoldID: "hold"})
			return err
		},
		"release": func(l *Ledger) error {
			_, err := l.Release(t.Context(), "hold")
			return err
		},
		"expire": func(l *Ledger) error {
			_, err := l.Expire(t.Context(), 0)
			return err
		},
	}
	writes := []string{"lockAccounts", "lockTransfer", "insertTransfer", "closeHold", "saveTotals", "insertEntry", "createAccount"}
	for name, op := range ops {
		failures := 0
		for _, fail := range writes {
			now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
			l := NewMemory(Config{Now: func() time.Time { return now }})
			ctx := t.Context()
			for _, a := range []Account{{ID: "cash", Currency: "USD", Normal: Debit}, {ID: "revenue", Currency: "USD", Normal: Credit}} {
				if _, err := l.Open(ctx, a); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := l.Post(ctx, Transfer{ID: "hold", Debit: "cash", Credit: "revenue", Amount: 5, Hold: true, Timeout: time.Second}); err != nil {
				t.Fatal(err)
			}
			if name == "expire" {
				now = now.Add(time.Minute)
			}
			l.store = &failingStore{memory: l.store.(*memory), fail: fail}
			if err := op(l); errors.Is(err, errWrite) {
				failures++
			}
		}
		if failures == 0 {
			t.Errorf("%s never failed", name)
		}
	}
}

func TestCaptureOverflow(t *testing.T) {
	ctx := t.Context()
	l := NewMemory(Config{})
	for _, a := range []Account{{ID: "a", Currency: "USD", Normal: Debit}, {ID: "b", Currency: "USD", Normal: Credit}, {ID: "c", Currency: "USD", Normal: Credit}, {ID: "d", Currency: "USD", Normal: Debit}} {
		if _, err := l.Open(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	const max = int64(1<<63 - 1)
	if _, err := l.Post(ctx, Transfer{ID: "h", Debit: "a", Credit: "b", Amount: 10, Hold: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Post(ctx, Transfer{ID: "full", Debit: "a", Credit: "c", Amount: max}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Capture(ctx, Capture{ID: "x", HoldID: "h"}); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
	if _, err := l.Post(ctx, Transfer{ID: "h2", Debit: "d", Credit: "c", Amount: 1, Hold: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Capture(ctx, Capture{ID: "y", HoldID: "h2"}); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
}

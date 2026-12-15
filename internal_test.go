package book

import (
	"context"
	"errors"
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

func TestPostgresArguments(t *testing.T) {
	s := &sqlStore{postgres: true}
	if got := s.rebind("SELECT ? WHERE a = ? AND b = 'é'"); got != "SELECT $1 WHERE a = $2 AND b = 'é'" {
		t.Fatal(got)
	}
	now := time.Date(2026, 12, 15, 9, 0, 0, 1000, time.UTC)
	if s.timeArg(now) != now || s.timeArg(time.Time{}) != nil || s.flagArg(true) != true {
		t.Fatal("postgres arguments")
	}
	lite := &sqlStore{}
	if lite.rebind("?") != "?" || lite.timeArg(now) != now.UnixMicro() || lite.flagArg(true) != 1 || lite.flagArg(false) != 0 {
		t.Fatal("sqlite arguments")
	}
}

type pgError struct{ code string }

func (e pgError) Error() string    { return "pg " + e.code }
func (e pgError) SQLState() string { return e.code }

type liteError struct{ code int }

func (e liteError) Error() string { return "sqlite " + strconv.Itoa(e.code) }
func (e liteError) Code() int     { return e.code }

func TestUniqueViolation(t *testing.T) {
	s := &sqlStore{}
	for err, want := range map[error]bool{
		pgError{"23505"}: true, pgError{"40001"}: false,
		liteError{2067}: true, liteError{1555}: true, liteError{5}: false,
		errors.New("other"): false,
	} {
		if s.uniqueViolation(err) != want {
			t.Errorf("%v: %t", err, !want)
		}
	}
}

func TestScanErrors(t *testing.T) {
	if _, err := decodeMetadata([]byte("[1]")); err == nil {
		t.Fatal("bad metadata decoded")
	}
	var at time.Time
	if err := (dbTime{&at}).Scan("2026"); err == nil {
		t.Fatal("string scanned as time")
	}
	local := time.Date(2026, 1, 1, 9, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if err := (dbTime{&at}).Scan(local); err != nil || at.Location() != time.UTC || !at.Equal(local) {
		t.Fatalf("%v %v", at, err)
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

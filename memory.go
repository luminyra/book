package book

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"
)

// NewMemory returns a ledger that keeps its records in memory, for tests and
// examples. It behaves as a SQL ledger does, but loses everything when the
// process ends, and does not join cask transactions.
func NewMemory(cfg Config) *Ledger {
	return newLedger(&memory{accounts: map[string]Account{}, transfers: map[string]Transfer{}}, cfg)
}

type memory struct {
	mu        sync.Mutex
	accounts  map[string]Account
	transfers map[string]Transfer
	lines     []Entry
	seq       int64
}

func (m *memory) schema() []string { return nil }

// update stages fn's writes and applies them when it succeeds.
func (m *memory) update(ctx context.Context, fn func(w writer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w := &memoryWriter{m: m, accounts: map[string]Account{}, transfers: map[string]Transfer{}, seq: m.seq}
	if err := fn(w); err != nil {
		return err
	}
	maps.Copy(m.accounts, w.accounts)
	maps.Copy(m.transfers, w.transfers)
	m.lines = append(m.lines, w.entries...)
	m.seq = w.seq
	return nil
}

func (m *memory) account(ctx context.Context, id string) (Account, error) {
	if err := ctx.Err(); err != nil {
		return Account{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.accounts[id]
	if !ok {
		return Account{}, fail(ErrNotFound, "account %s", id)
	}
	return copyAccount(a), nil
}

func (m *memory) transfer(ctx context.Context, id string) (Transfer, error) {
	if err := ctx.Err(); err != nil {
		return Transfer{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.transfers[id]
	if !ok {
		return Transfer{}, fail(ErrNotFound, "transfer %s", id)
	}
	return copyTransfer(t), nil
}

func (m *memory) entries(ctx context.Context, account string, after int64, limit int, newest bool) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Entry{}
	all := m.lines
	if newest {
		all = slices.Clone(all)
		slices.Reverse(all)
	}
	for _, e := range all {
		if len(out) == limit {
			break
		}
		if e.Account != account || after > 0 && (newest && e.Seq >= after || !newest && e.Seq <= after) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *memory) expired(ctx context.Context, now time.Time, limit int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var holds []Transfer
	for _, t := range m.transfers {
		if t.State == Pending && !t.ExpiresAt.IsZero() && !t.ExpiresAt.After(now) {
			holds = append(holds, t)
		}
	}
	slices.SortFunc(holds, func(a, b Transfer) int { return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), cmp.Compare(a.Seq, b.Seq)) })
	ids := []string{}
	for _, t := range holds[:min(limit, len(holds))] {
		ids = append(ids, t.ID)
	}
	return ids, nil
}

// memoryWriter stages writes over the records of a memory store, whose lock
// its transaction holds.
type memoryWriter struct {
	m         *memory
	accounts  map[string]Account
	transfers map[string]Transfer
	entries   []Entry
	seq       int64
}

func (w *memoryWriter) lookupAccount(id string) (Account, bool) {
	if a, ok := w.accounts[id]; ok {
		return a, true
	}
	a, ok := w.m.accounts[id]
	return a, ok
}

func (w *memoryWriter) lockAccounts(ids []string) (map[string]Account, error) {
	out := map[string]Account{}
	for _, id := range ids {
		if a, ok := w.lookupAccount(id); ok {
			out[id] = copyAccount(a)
		}
	}
	return out, nil
}

func (w *memoryWriter) createAccount(a Account) (Account, error) {
	if got, ok := w.lookupAccount(a.ID); ok {
		return copyAccount(got), nil
	}
	w.accounts[a.ID] = copyAccount(a)
	return copyAccount(a), nil
}

func (w *memoryWriter) lockTransfer(id string) (Transfer, bool, error) {
	if t, ok := w.transfers[id]; ok {
		return copyTransfer(t), true, nil
	}
	t, ok := w.m.transfers[id]
	return copyTransfer(t), ok, nil
}

func (w *memoryWriter) readTransfer(id string) (Transfer, bool, error) { return w.lockTransfer(id) }

func (w *memoryWriter) insertTransfer(t Transfer) (Transfer, error) {
	if _, found, _ := w.lockTransfer(t.ID); found {
		return Transfer{}, fail(ErrConflict, "transfer %s is recorded", t.ID)
	}
	w.seq++
	t.Seq = w.seq
	w.transfers[t.ID] = copyTransfer(t)
	return copyTransfer(t), nil
}

func (w *memoryWriter) closeHold(t Transfer) error {
	w.transfers[t.ID] = copyTransfer(t)
	return nil
}

func (w *memoryWriter) saveTotals(a Account) error {
	w.accounts[a.ID] = copyAccount(a)
	return nil
}

func (w *memoryWriter) insertEntry(e Entry) error {
	w.seq++
	e.Seq = w.seq
	w.entries = append(w.entries, e)
	return nil
}

func copyAccount(a Account) Account {
	a.Metadata = cloneMetadata(a.Metadata)
	return a
}

func copyTransfer(t Transfer) Transfer {
	t.Metadata = cloneMetadata(t.Metadata)
	return t
}

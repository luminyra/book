package book

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"time"
)

// Config configures a [Ledger].
type Config struct {
	// Prefix names the tables of a SQL ledger: <prefix>_accounts,
	// <prefix>_transfers and <prefix>_entries. It may be qualified by a
	// schema, as in "billing.book", and consists of ASCII letters, digits
	// and underscores. Empty means "book". A memory ledger ignores it.
	Prefix string
	// Now returns the time recorded on accounts, transfers and entries, and
	// against which holds expire. Nil means time.Now. Times are kept in UTC
	// to the microsecond.
	Now func() time.Time
}

// Ledger keeps accounts and the transfers between them. Every change of a
// balance is a transfer that debits one account and credits another by the
// same amount, recorded once under its ID however often it is posted. It is
// safe for concurrent use.
type Ledger struct {
	store store
	now   func() time.Time
}

// store keeps a ledger's records. Ledger holds the rules; a store reads,
// locks and writes rows.
type store interface {
	// update runs fn in one transaction.
	update(ctx context.Context, fn func(w writer) error) error
	account(ctx context.Context, id string) (Account, error)
	transfer(ctx context.Context, id string) (Transfer, error)
	entries(ctx context.Context, account string, after int64, limit int, newest bool) ([]Entry, error)
	expired(ctx context.Context, now time.Time, limit int) ([]string, error)
	schema() []string
}

// writer changes records inside a transaction of a store.
type writer interface {
	// lockAccounts reads and locks the accounts that exist among ids, in
	// the order of their IDs, so that concurrent transactions never wait
	// for each other in a cycle.
	lockAccounts(ids []string) (map[string]Account, error)
	// createAccount inserts a, unless an account has its ID, and returns
	// the account recorded under it.
	createAccount(a Account) (Account, error)
	// lockTransfer reads and locks a transfer; found is false when none
	// has the ID. Lock the accounts of a transfer before the transfer, so
	// that concurrent transactions never wait for each other in a cycle.
	lockTransfer(id string) (t Transfer, found bool, err error)
	// readTransfer reads a transfer like lockTransfer without locking it.
	readTransfer(id string) (t Transfer, found bool, err error)
	insertTransfer(t Transfer) (Transfer, error)
	// closeHold records a hold's new state, captured amount and close time.
	closeHold(t Transfer) error
	// saveTotals records an account's totals.
	saveTotals(a Account) error
	insertEntry(e Entry) error
}

func newLedger(s store, cfg Config) *Ledger {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Ledger{store: s, now: func() time.Time { return now().UTC().Truncate(time.Microsecond) }}
}

// Schema returns the DDL of a SQL ledger's tables and indexes, one
// statement per element, for PostgreSQL or SQLite. Add it to your
// migrations, or run [Ledger.CreateTables]. A memory ledger has none.
func (l *Ledger) Schema() []string { return l.store.schema() }

// Open opens an account. Opening an account that exists returns it, if it
// was opened with the same currency, normal side, NoOverdraft and metadata,
// and fails with ErrConflict otherwise, so it is safe to open an account
// every time it is needed.
func (l *Ledger) Open(ctx context.Context, a Account) (Account, error) {
	if err := a.validate(); err != nil {
		return Account{}, err
	}
	a.Metadata = cloneMetadata(a.Metadata)
	a.CreatedAt = l.now()
	var out Account
	err := l.store.update(ctx, func(w writer) error {
		got, err := w.createAccount(a)
		if err != nil {
			return err
		}
		if !a.same(got) {
			return fail(ErrConflict, "account %s is open with other settings", a.ID)
		}
		out = got
		return nil
	})
	return out, err
}

// Account returns an account with its totals.
func (l *Ledger) Account(ctx context.Context, id string) (Account, error) {
	return l.store.account(ctx, id)
}

// Transfer returns a transfer, hold or capture.
func (l *Ledger) Transfer(ctx context.Context, id string) (Transfer, error) {
	return l.store.transfer(ctx, id)
}

// Post records transfers and holds, all of them or none. Each changes the
// totals of its accounts as it is applied, in order, so a later transfer
// sees the balances that the earlier ones left. A transfer whose ID is
// recorded is not applied again: Post returns the recorded transfer in its
// place, or fails with ErrConflict if it asked for something else.
//
// Post fails with ErrNotFound when an account is not open, ErrCurrency when
// the accounts hold different currencies, and ErrInsufficientFunds when an
// account with NoOverdraft would be left with less than zero available.
//
// It runs in the transaction of a github.com/luminyra/cask DB that its
// context carries, when a SQL ledger's DB carries one, so that transfers
// commit or roll back with the change they record.
func (l *Ledger) Post(ctx context.Context, transfers ...Transfer) ([]Transfer, error) {
	if len(transfers) == 0 {
		return nil, fail(ErrInvalid, "no transfers")
	}
	seen := map[string]bool{}
	var ids []string
	for _, t := range transfers {
		if err := t.validate(); err != nil {
			return nil, err
		}
		if seen[t.ID] {
			return nil, fail(ErrInvalid, "transfer %s appears twice", t.ID)
		}
		seen[t.ID] = true
		ids = append(ids, t.Debit, t.Credit)
	}
	var out []Transfer
	err := l.store.update(ctx, func(w writer) error {
		out = out[:0]
		accounts, err := w.lockAccounts(ids)
		if err != nil {
			return err
		}
		changed := map[string]bool{}
		for _, t := range transfers {
			recorded, found, err := w.lockTransfer(t.ID)
			if err != nil {
				return err
			}
			if found {
				if !t.sameRequest(recorded) {
					return fail(ErrConflict, "transfer %s is recorded with other contents", t.ID)
				}
				out = append(out, recorded)
				continue
			}
			rec, err := l.apply(w, accounts, t)
			if err != nil {
				return err
			}
			changed[t.Debit], changed[t.Credit] = true, true
			out = append(out, rec)
		}
		return saveTotals(w, accounts, changed)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// apply records a new transfer or hold and changes the totals in accounts.
func (l *Ledger) apply(w writer, accounts map[string]Account, t Transfer) (Transfer, error) {
	debit, ok := accounts[t.Debit]
	if !ok {
		return Transfer{}, fail(ErrNotFound, "account %s of transfer %s", t.Debit, t.ID)
	}
	credit, ok := accounts[t.Credit]
	if !ok {
		return Transfer{}, fail(ErrNotFound, "account %s of transfer %s", t.Credit, t.ID)
	}
	if debit.Currency != credit.Currency || t.Currency != "" && t.Currency != debit.Currency {
		return Transfer{}, fail(ErrCurrency, "transfer %s in %s from %s in %s to %s in %s",
			t.ID, cmp.Or(t.Currency, debit.Currency), debit.ID, debit.Currency, credit.ID, credit.Currency)
	}
	now := l.now()
	t.Currency = debit.Currency
	t.Metadata = cloneMetadata(t.Metadata)
	t.CreatedAt = now
	var err error
	if t.Hold {
		t.State = Pending
		if t.Timeout > 0 {
			t.ExpiresAt = now.Add(t.Timeout).Truncate(time.Microsecond)
		}
		debit.DebitsPending, err = add(debit.DebitsPending, t.Amount, debit.ID)
		if err == nil {
			credit.CreditsPending, err = add(credit.CreditsPending, t.Amount, credit.ID)
		}
	} else {
		t.State = Posted
		debit.DebitsPosted, err = add(debit.DebitsPosted, t.Amount, debit.ID)
		if err == nil {
			credit.CreditsPosted, err = add(credit.CreditsPosted, t.Amount, credit.ID)
		}
	}
	if err != nil {
		return Transfer{}, err
	}
	for _, a := range []Account{debit, credit} {
		if a.NoOverdraft && a.Available() < 0 {
			return Transfer{}, fail(ErrInsufficientFunds, "transfer %s of %d %s: account %s has %d available",
				t.ID, t.Amount, t.Currency, a.ID, accounts[a.ID].Available())
		}
	}
	rec, err := w.insertTransfer(t)
	if err != nil {
		return Transfer{}, err
	}
	accounts[debit.ID], accounts[credit.ID] = debit, credit
	if !t.Hold {
		if err := writeEntries(w, rec, debit, credit); err != nil {
			return Transfer{}, err
		}
	}
	return rec, nil
}

// Capture posts all or part of a pending hold and returns the rest to its
// accounts, in one step. It returns the posted transfer. A capture whose ID
// is recorded is returned as it was, or fails with ErrConflict if it asked
// for something else; a hold that is no longer pending fails with
// ErrHoldClosed, as does one whose expiry has passed though [Ledger.Expire]
// has not released it yet.
func (l *Ledger) Capture(ctx context.Context, c Capture) (Transfer, error) {
	if err := c.validate(); err != nil {
		return Transfer{}, err
	}
	var out Transfer
	err := l.store.update(ctx, func(w writer) error {
		accounts, err := lockHoldAccounts(w, c.HoldID)
		if err != nil {
			return err
		}
		recorded, found, err := w.lockTransfer(c.ID)
		if err != nil {
			return err
		}
		if found {
			if recorded.HoldID != c.HoldID || c.Amount != 0 && c.Amount != recorded.Amount ||
				c.Code != "" && c.Code != recorded.Code || !maps.Equal(c.Metadata, recorded.Metadata) {
				return fail(ErrConflict, "transfer %s is recorded with other contents", c.ID)
			}
			out = recorded
			return nil
		}
		hold, err := l.pendingHold(w, c.HoldID)
		if err != nil {
			return err
		}
		amount := cmp.Or(c.Amount, hold.Amount)
		if amount > hold.Amount {
			return fail(ErrInvalid, "capture %s of %d from hold %s of %d", c.ID, amount, hold.ID, hold.Amount)
		}
		if accounts == nil {
			// The hold committed after lockHoldAccounts looked for it. This
			// locks the accounts after the transfer, against the usual
			// order, so a concurrent transaction can deadlock with it. The
			// database aborts one of them: a transaction of the ledger's own
			// retries, but in the caller's transaction the error reaches
			// the caller, who retries the transaction.
			if accounts, err = w.lockAccounts([]string{hold.Debit, hold.Credit}); err != nil {
				return err
			}
		}
		debit, credit := accounts[hold.Debit], accounts[hold.Credit]
		debit.DebitsPending -= hold.Amount
		credit.CreditsPending -= hold.Amount
		if debit.DebitsPosted, err = add(debit.DebitsPosted, amount, debit.ID); err != nil {
			return err
		}
		if credit.CreditsPosted, err = add(credit.CreditsPosted, amount, credit.ID); err != nil {
			return err
		}
		now := l.now()
		out, err = w.insertTransfer(Transfer{
			ID: c.ID, Debit: hold.Debit, Credit: hold.Credit, Amount: amount, Currency: hold.Currency,
			Code: cmp.Or(c.Code, hold.Code), Metadata: cloneMetadata(c.Metadata),
			State: Posted, HoldID: hold.ID, CreatedAt: now,
		})
		if err != nil {
			return err
		}
		hold.State, hold.CapturedAmount, hold.ClosedAt = Captured, amount, now
		if err := w.closeHold(hold); err != nil {
			return err
		}
		if err := writeEntries(w, out, debit, credit); err != nil {
			return err
		}
		accounts[debit.ID], accounts[credit.ID] = debit, credit
		return saveTotals(w, accounts, map[string]bool{debit.ID: true, credit.ID: true})
	})
	return out, err
}

// lockHoldAccounts locks the accounts of a pending hold, which Capture and
// close lock before the hold as Post does, and returns nil when id is not
// a pending hold. A transfer's accounts never change, and a hold that is
// no longer pending never is again, so reading the hold unlocked suffices.
func lockHoldAccounts(w writer, id string) (map[string]Account, error) {
	hold, found, err := w.readTransfer(id)
	if err != nil || !found || !hold.Hold || hold.State != Pending {
		return nil, err
	}
	return w.lockAccounts([]string{hold.Debit, hold.Credit})
}

// pendingHold locks a hold that can still be captured.
func (l *Ledger) pendingHold(w writer, id string) (Transfer, error) {
	hold, found, err := w.lockTransfer(id)
	switch {
	case err != nil:
		return Transfer{}, err
	case !found:
		return Transfer{}, fail(ErrNotFound, "hold %s", id)
	case !hold.Hold:
		return Transfer{}, fail(ErrInvalid, "transfer %s is not a hold", id)
	case hold.State != Pending:
		return Transfer{}, fail(ErrHoldClosed, "hold %s is %s", id, hold.State)
	case !hold.ExpiresAt.IsZero() && !l.now().Before(hold.ExpiresAt):
		return Transfer{}, fail(ErrHoldClosed, "hold %s expired at %s", id, hold.ExpiresAt.Format(time.RFC3339Nano))
	}
	return hold, nil
}

// Release returns a pending hold's amount to its accounts and returns the
// hold. Releasing a hold that is already released or expired returns it as
// it is; one that was captured fails with ErrHoldClosed.
func (l *Ledger) Release(ctx context.Context, holdID string) (Transfer, error) {
	if err := validID("hold ID", holdID); err != nil {
		return Transfer{}, err
	}
	hold, _, err := l.close(ctx, holdID, Released, time.Time{})
	return hold, err
}

// Expire releases holds whose timeout has passed, at most limit of them,
// each in a transaction of its own, or in a savepoint of its own when ctx
// carries a cask transaction, and returns how many it released. Run
// it periodically: until it runs, an expired hold can no longer be
// captured, but still counts against the available balance. A limit of
// zero means 1000.
func (l *Ledger) Expire(ctx context.Context, limit int) (int, error) {
	if limit < 0 {
		return 0, fail(ErrInvalid, "limit %d", limit)
	}
	now := l.now()
	ids, err := l.store.expired(ctx, now, cmp.Or(limit, 1000))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		_, closed, err := l.close(ctx, id, Expired, now)
		if err != nil {
			return n, err
		}
		if closed {
			n++
		}
	}
	return n, nil
}

// close releases a pending hold as Released, or as Expired when its expiry
// is at or before asOf, and reports whether it did.
func (l *Ledger) close(ctx context.Context, id string, state State, asOf time.Time) (Transfer, bool, error) {
	var out Transfer
	var closed bool
	err := l.store.update(ctx, func(w writer) error {
		closed = false
		accounts, err := lockHoldAccounts(w, id)
		if err != nil {
			return err
		}
		hold, found, err := w.lockTransfer(id)
		switch {
		case err != nil:
			return err
		case !found:
			return fail(ErrNotFound, "hold %s", id)
		case !hold.Hold:
			return fail(ErrInvalid, "transfer %s is not a hold", id)
		case hold.State == Captured && state == Released:
			return fail(ErrHoldClosed, "hold %s was captured", id)
		case hold.State != Pending, state == Expired && (hold.ExpiresAt.IsZero() || hold.ExpiresAt.After(asOf)):
			out = hold
			return nil
		}
		if accounts == nil {
			// The hold committed after lockHoldAccounts looked for it. This
			// locks the accounts after the transfer, against the usual
			// order, so a concurrent transaction can deadlock with it. The
			// database aborts one of them: a transaction of the ledger's own
			// retries, but in the caller's transaction the error reaches
			// the caller, who retries the transaction.
			if accounts, err = w.lockAccounts([]string{hold.Debit, hold.Credit}); err != nil {
				return err
			}
		}
		debit, credit := accounts[hold.Debit], accounts[hold.Credit]
		debit.DebitsPending -= hold.Amount
		credit.CreditsPending -= hold.Amount
		accounts[debit.ID], accounts[credit.ID] = debit, credit
		hold.State = state
		hold.ClosedAt = cmp.Or(asOf, l.now())
		if err := w.closeHold(hold); err != nil {
			return err
		}
		out, closed = hold, true
		return saveTotals(w, accounts, map[string]bool{debit.ID: true, credit.ID: true})
	})
	return out, closed, err
}

// Entries returns a page of an account's statement: the entries of its
// posted transfers, oldest first unless the page asks for the newest.
func (l *Ledger) Entries(ctx context.Context, account string, p Page) ([]Entry, error) {
	limit, err := p.limit()
	if err != nil {
		return nil, err
	}
	if _, err := l.store.account(ctx, account); err != nil {
		return nil, err
	}
	return l.store.entries(ctx, account, p.After, limit, p.Newest)
}

// writeEntries records the entries of a posted transfer on its accounts,
// whose totals already include it.
func writeEntries(w writer, t Transfer, debit, credit Account) error {
	for _, e := range []Entry{
		{Account: debit.ID, Side: Debit, Balance: debit.Balance()},
		{Account: credit.ID, Side: Credit, Balance: credit.Balance()},
	} {
		e.Transfer, e.Amount, e.Code, e.CreatedAt = t.ID, t.Amount, t.Code, t.CreatedAt
		if err := w.insertEntry(e); err != nil {
			return err
		}
	}
	return nil
}

func saveTotals(w writer, accounts map[string]Account, changed map[string]bool) error {
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		if err := w.saveTotals(accounts[id]); err != nil {
			return err
		}
	}
	return nil
}

// add adds a positive amount to a total, failing with ErrOverflow past the
// range of an int64.
func add(total, amount int64, account string) (int64, error) {
	if total > math.MaxInt64-amount {
		return 0, fail(ErrOverflow, "account %s", account)
	}
	return total + amount, nil
}

func cloneMetadata(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

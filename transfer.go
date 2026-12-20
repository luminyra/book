package book

import (
	"cmp"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// State is where a transfer stands.
type State string

const (
	// Posted transfers moved their amount: plain transfers, and captures of
	// holds.
	Posted State = "posted"
	// Pending holds reserve their amount until they are captured, released
	// or expire.
	Pending State = "pending"
	// Captured holds moved what a capture took, and returned the rest.
	Captured State = "captured"
	// Released holds returned their amount.
	Released State = "released"
	// Expired holds returned their amount when their timeout passed.
	Expired State = "expired"
)

// Transfer debits one account and credits another by the same amount, in
// one currency. Every change of a balance is a transfer, so the debits and
// credits of each currency always add up to the same total.
//
// A transfer with Hold set is a hold: it moves nothing yet, but counts in
// the pending totals of both accounts until [Ledger.Capture] posts all or
// part of it, [Ledger.Release] returns it, or its Timeout passes.
type Transfer struct {
	// ID identifies the transfer and makes posting it idempotent: posting
	// a transfer whose ID is recorded returns the recorded one, if it asks
	// for the same thing, and fails with ErrConflict otherwise. Use an ID
	// derived from what caused the transfer, such as "payment:pi_123", so
	// that a retry after a lost answer cannot post twice. It is 1 to 255
	// bytes of UTF-8 text without control characters or spaces.
	ID string
	// Debit and Credit are the IDs of the accounts, which must differ and
	// hold the same currency.
	Debit, Credit string
	// Amount is positive, in the currency's smallest unit.
	Amount int64
	// Currency, when set, must be the accounts' currency. The ledger fills
	// it in.
	Currency string
	// Hold makes the transfer a hold. It stays set on the recorded hold.
	Hold bool
	// Timeout, for a hold, is how long it stays pending before
	// [Ledger.Expire] releases it. Zero means until it is captured or
	// released.
	Timeout time.Duration
	// Code classifies the transfer for your reports, such as "topup" or
	// "refund", in up to 64 bytes of UTF-8 without control characters.
	Code string
	// Metadata are labels of your own, at most 32 of them, keys up to 64
	// bytes and values up to 512, in UTF-8 without NUL.
	Metadata map[string]string

	// Set by the ledger.

	// Seq orders transfers as they were recorded.
	Seq int64
	// State is Posted for plain transfers and captures, and Pending,
	// Captured, Released or Expired for holds.
	State State
	// HoldID is the hold that a capture took its amount from.
	HoldID string
	// CapturedAmount is what a capture took from a captured hold.
	CapturedAmount int64
	// ExpiresAt is when a hold with a timeout expires.
	ExpiresAt time.Time
	// CreatedAt is when the transfer was recorded, and ClosedAt when a
	// hold stopped being pending.
	CreatedAt, ClosedAt time.Time
}

// sameRequest reports whether t asks for what the recorded transfer r did.
func (t Transfer) sameRequest(r Transfer) bool {
	return r.HoldID == "" && t.ID == r.ID && t.Debit == r.Debit && t.Credit == r.Credit && t.Amount == r.Amount &&
		(t.Currency == "" || t.Currency == r.Currency) && t.Hold == r.Hold &&
		t.Timeout == r.Timeout && t.Code == r.Code && maps.Equal(t.Metadata, r.Metadata)
}

func (t Transfer) validate() error {
	if err := validID("transfer ID", t.ID); err != nil {
		return err
	}
	if err := validID("debit account of transfer "+t.ID, t.Debit); err != nil {
		return err
	}
	if err := validID("credit account of transfer "+t.ID, t.Credit); err != nil {
		return err
	}
	switch {
	case t.Debit == t.Credit:
		return fail(ErrInvalid, "transfer %s debits and credits %s", t.ID, t.Debit)
	case t.Amount <= 0:
		return fail(ErrInvalid, "transfer %s: amount %d is not positive", t.ID, t.Amount)
	case t.Currency != "" && !currencyPattern.MatchString(t.Currency):
		return fail(ErrInvalid, "transfer %s: currency %q", t.ID, t.Currency)
	case t.Timeout < 0 || t.Timeout != 0 && !t.Hold:
		return fail(ErrInvalid, "transfer %s: timeout %s", t.ID, t.Timeout)
	case len(t.Code) > 64:
		return fail(ErrInvalid, "transfer %s: code longer than 64 bytes", t.ID)
	case !validCode(t.Code):
		return fail(ErrInvalid, "transfer %s: code %q", t.ID, t.Code)
	case t.Seq != 0 || t.State != "" || t.HoldID != "" || t.CapturedAmount != 0 ||
		!t.ExpiresAt.IsZero() || !t.CreatedAt.IsZero() || !t.ClosedAt.IsZero():
		return fail(ErrInvalid, "transfer %s: fields set by the ledger are set", t.ID)
	}
	return validMetadata("transfer "+t.ID, t.Metadata)
}

// Capture posts all or part of a pending hold, from the hold's debit
// account to its credit account, and returns the rest to them.
type Capture struct {
	// ID identifies the posted transfer, as Transfer.ID does.
	ID string
	// HoldID is the hold.
	HoldID string
	// Amount is what to post, at most the hold's amount. Zero posts all of
	// it.
	Amount int64
	// Code and Metadata label the posted transfer. An empty Code takes the
	// hold's.
	Code     string
	Metadata map[string]string
}

func (c Capture) validate() error {
	if err := validID("capture ID", c.ID); err != nil {
		return err
	}
	if err := validID("hold ID", c.HoldID); err != nil {
		return err
	}
	switch {
	case c.ID == c.HoldID:
		return fail(ErrInvalid, "capture %s has the ID of its hold", c.ID)
	case c.Amount < 0:
		return fail(ErrInvalid, "capture %s: amount %d is negative", c.ID, c.Amount)
	case len(c.Code) > 64:
		return fail(ErrInvalid, "capture %s: code longer than 64 bytes", c.ID)
	case !validCode(c.Code):
		return fail(ErrInvalid, "capture %s: code %q", c.ID, c.Code)
	}
	return validMetadata("capture "+c.ID, c.Metadata)
}

// Entry is one line of an account's statement: the debit or credit that a
// posted transfer made to the account, and the posted balance after it.
// Holds make no entries until they are captured.
type Entry struct {
	// Seq orders the entries of all accounts as they were recorded.
	Seq int64
	// Account and Transfer are the IDs of the account and the transfer.
	Account, Transfer string
	// Side is the side of the account that the transfer changed.
	Side Side
	// Amount is the transfer's amount, positive.
	Amount int64
	// Balance is the account's posted balance after the entry, on its
	// normal side.
	Balance int64
	// Code is the transfer's code.
	Code string
	// CreatedAt is when the transfer was recorded.
	CreatedAt time.Time
}

// Change returns the entry's effect on the balance: its amount on the
// account's normal side, and its negation on the other.
func (e Entry) Change(normal Side) int64 {
	if e.Side == normal {
		return e.Amount
	}
	return -e.Amount
}

// Page selects entries of a statement.
type Page struct {
	// After, when positive, starts after the entry with this Seq: the next
	// page begins after the last Seq of the previous one.
	After int64
	// Limit bounds the entries returned, 1 to 1000; zero means 100.
	Limit int
	// Newest lists the newest entries first, and After then continues with
	// older ones.
	Newest bool
}

func (p Page) limit() (int, error) {
	if p.Limit < 0 || p.Limit > 1000 || p.After < 0 {
		return 0, fail(ErrInvalid, "page limit %d after %d", p.Limit, p.After)
	}
	return cmp.Or(p.Limit, 100), nil
}

// validCode reports whether code is UTF-8 without control characters.
func validCode(code string) bool {
	return utf8.ValidString(code) && !strings.ContainsFunc(code, unicode.IsControl)
}

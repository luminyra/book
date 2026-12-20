package book

import (
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Side is the side of an account that a transfer changes: a transfer
// debits one account and credits another by the same amount.
type Side uint8

const (
	// Debit is the left side. Assets and expenses grow with debits.
	Debit Side = 1
	// Credit is the right side. Liabilities, equity and income grow with
	// credits.
	Credit Side = 2
)

// String returns "debit" or "credit".
func (s Side) String() string {
	switch s {
	case Debit:
		return "debit"
	case Credit:
		return "credit"
	}
	return "side(" + strconv.Itoa(int(s)) + ")"
}

// Account holds one currency. It keeps four running totals, of posted and
// pending debits and credits, from which its balances follow.
type Account struct {
	// ID names the account, such as "assets:stripe:usd" or
	// "customer:42:credits". It is 1 to 255 bytes of UTF-8 text without
	// control characters or spaces.
	ID string
	// Currency is the unit of every amount on the account: an ISO 4217
	// code, such as "USD", or a unit of your own, such as "CREDITS". It is
	// 1 to 16 upper-case letters, digits and underscores, starting with a
	// letter. Amounts count its smallest unit, such as cents.
	Currency string
	// Normal is the side the account's balance grows on: Debit for assets
	// and expenses, Credit for liabilities, equity and income.
	Normal Side
	// NoOverdraft refuses a transfer or hold that would take the available
	// balance below zero, as for a customer's prepaid credit.
	NoOverdraft bool
	// Metadata are labels of your own, at most 32 of them, keys up to 64
	// bytes and values up to 512, in UTF-8 without NUL.
	Metadata map[string]string

	// The totals, in the currency's smallest unit. Posted totals change with
	// transfers and captures; pending totals with holds.
	DebitsPosted, CreditsPosted, DebitsPending, CreditsPending int64
	// CreatedAt is when the account was opened.
	CreatedAt time.Time
}

// Balance returns the posted balance on the account's normal side: debits
// less credits for a debit account, credits less debits for a credit one.
func (a Account) Balance() int64 {
	if a.Normal == Debit {
		return a.DebitsPosted - a.CreditsPosted
	}
	return a.CreditsPosted - a.DebitsPosted
}

// Held returns what pending holds reserve against the balance: the pending
// amounts on the side opposite to the normal one.
func (a Account) Held() int64 {
	if a.Normal == Debit {
		return a.CreditsPending
	}
	return a.DebitsPending
}

// Available returns the balance less what holds reserve. Pending amounts
// that would add to the balance do not count until they are captured. A
// result below the int64 range, possible only on an overdrawn account
// without NoOverdraft, is math.MinInt64 rather than a wrapped value.
func (a Account) Available() int64 {
	b, h := a.Balance(), a.Held()
	if b < math.MinInt64+h {
		return math.MinInt64
	}
	return b - h
}

// same reports whether b opens the same account as a.
func (a Account) same(b Account) bool {
	return a.ID == b.ID && a.Currency == b.Currency && a.Normal == b.Normal &&
		a.NoOverdraft == b.NoOverdraft && maps.Equal(a.Metadata, b.Metadata)
}

func (a Account) validate() error {
	if err := validID("account ID", a.ID); err != nil {
		return err
	}
	if !currencyPattern.MatchString(a.Currency) {
		return fail(ErrInvalid, "account %s: currency %q", a.ID, a.Currency)
	}
	if a.Normal != Debit && a.Normal != Credit {
		return fail(ErrInvalid, "account %s: normal side %d", a.ID, a.Normal)
	}
	if a.DebitsPosted != 0 || a.CreditsPosted != 0 || a.DebitsPending != 0 || a.CreditsPending != 0 {
		return fail(ErrInvalid, "account %s: totals are set by transfers", a.ID)
	}
	return validMetadata("account "+a.ID, a.Metadata)
}

var currencyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,15}$`)

// validID checks an account or transfer ID.
func validID(what, id string) error {
	if id == "" || len(id) > 255 || !utf8.ValidString(id) ||
		strings.ContainsFunc(id, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return fail(ErrInvalid, "%s %q", what, id)
	}
	return nil
}

// validText reports whether s is UTF-8 without NUL, which PostgreSQL text
// and JSONB columns refuse.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validMetadata(what string, m map[string]string) error {
	if len(m) > 32 {
		return fail(ErrInvalid, "%s: %d metadata entries, at most 32", what, len(m))
	}
	for k, v := range m {
		if k == "" || len(k) > 64 || len(v) > 512 || !validText(k) || !validText(v) {
			return fail(ErrInvalid, "%s: metadata %q", what, k)
		}
	}
	return nil
}

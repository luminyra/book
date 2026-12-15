package book

import "github.com/luminyra/errs"

// Errors returned by this package. Compare them with [errors.Is]; returned
// errors wrap them with the account or transfer concerned. Every error
// carries an errs.Code, such as BOOK_INSUFFICIENT_FUNDS.
var (
	// ErrNotFound reports an account, transfer or hold that does not exist.
	ErrNotFound = errs.Sentinel("book: not found", errs.Code.Attr("BOOK_NOT_FOUND"))

	// ErrInvalid reports an invalid account, transfer or argument, such as
	// an amount that is not positive, a transfer between one account and
	// itself, or a capture of more than its hold reserved.
	ErrInvalid = errs.Sentinel("book: invalid input", errs.Code.Attr("BOOK_INVALID"))

	// ErrConflict reports an ID that is already taken by something else: an
	// account opened again with other settings, or a transfer posted again
	// under its ID with other accounts, amount, code or metadata. A request
	// repeated as it was is not a conflict; it returns what the first one
	// recorded.
	ErrConflict = errs.Sentinel("book: ID taken by a different request", errs.Code.Attr("BOOK_CONFLICT"))

	// ErrCurrency reports a transfer between accounts of different
	// currencies, or one whose currency is not its accounts'.
	ErrCurrency = errs.Sentinel("book: currency mismatch", errs.Code.Attr("BOOK_CURRENCY_MISMATCH"))

	// ErrInsufficientFunds reports a transfer or hold that would take an
	// account opened with NoOverdraft below zero. Holds count against the
	// available balance.
	ErrInsufficientFunds = errs.Sentinel("book: insufficient funds", errs.Code.Attr("BOOK_INSUFFICIENT_FUNDS"))

	// ErrHoldClosed reports a capture or release of a hold that is no
	// longer pending: captured, released or past its expiry.
	ErrHoldClosed = errs.Sentinel("book: hold is closed", errs.Code.Attr("BOOK_HOLD_CLOSED"))

	// ErrOverflow reports a transfer that would take an account's totals
	// beyond the range of an int64.
	ErrOverflow = errs.Sentinel("book: amount overflow", errs.Code.Attr("BOOK_OVERFLOW"))
)

// fail returns kind with details, printing as "book: <kind>: <details>".
func fail(kind error, format string, args ...any) error {
	return errs.Errorf("%w: "+format, append([]any{kind}, args...)...)
}

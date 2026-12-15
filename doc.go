// Package book is a double-entry ledger in PostgreSQL or SQLite: accounts in
// one currency each, and transfers that debit one account and credit another
// by the same amount, so the debits and credits of each currency always
// balance. Amounts are int64 counts of a currency's smallest unit, such as
// cents; nothing is ever a float.
//
// [Ledger.Open] opens an account, idempotently. [Ledger.Post] records
// transfers, all of a batch or none, each once under its ID however often it
// is posted again. An account opened with NoOverdraft refuses a transfer that
// would leave less than zero available, which suits prepaid credit.
//
// A hold is a transfer that reserves its amount without moving it yet:
// [Ledger.Capture] posts all or part of it, [Ledger.Release] returns it, and
// [Ledger.Expire] releases holds whose timeout passed. Reserve before a
// metered call, then capture what it cost.
//
// [Ledger.Entries] reads an account's statement, one entry per posted
// transfer with the balance after it.
//
// [New] keeps the ledger in a github.com/luminyra/cask DB and joins the
// transaction that a context carries, so transfers commit with the change
// they record. [NewMemory] keeps it in memory, for tests and examples.
package book

<img align="right" src="https://images.luminyra.dev/luminyra/github/book/logo-v5.webp" alt="An open ledger with two balanced columns." width="96" height="96">

# book

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/book.svg)](https://pkg.go.dev/github.com/luminyra/book)
[![CI](https://github.com/luminyra/book/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/book/actions/workflows/ci.yml)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

book keeps the books of a Go service. It is a double-entry ledger in PostgreSQL or SQLite: each account holds one currency, and every change of a balance is a transfer that debits one account and credits another by the same amount, so the books of each currency always balance. Use it for what customers paid, what they owe and what they have left of prepaid credit.

- **Exact money.** Amounts are int64 counts of a currency's smallest unit, such as cents. Nothing is ever a float, and a total that would leave the int64 range is refused, not wrapped.
- **Posted once.** A transfer is recorded under an ID you choose, such as `payment:pi_123`. Posting it again, after a timeout or a redelivered webhook, returns the recorded transfer; posting other contents under the same ID fails.
- **All or nothing.** `Post` records a batch of transfers in one transaction, and joins the [cask](https://github.com/luminyra/cask) transaction your context carries, so the ledger commits with the order or payment it records.
- **No overdraft.** An account opened with `NoOverdraft` refuses any transfer that would leave less than zero available, under a row lock, however many requests race for the last cent.
- **Holds.** Reserve an amount before a metered call, then capture what it cost and return the rest, or release it. Holds that time out are released by `Expire`.
- **Statements.** Every posted transfer leaves an entry on both accounts with the balance after it, read page by page.
- **Small.** The standard library, [cask](https://github.com/luminyra/cask) and [errs](https://github.com/luminyra/errs). Bring your own driver. `NewMemory` gives tests and examples a ledger without a database.

<p align="center"><img src="https://images.luminyra.dev/luminyra/github/book/cover.webp" alt="An open account book with a ribbon between two balanced pages." width="640"></p>

## Install

```sh
go get github.com/luminyra/book
```

## Getting started

A customer tops up prepaid credit through a payment provider, a metered call holds an estimate and captures what it cost, and a spend beyond the balance is refused:

```go
ctx := context.Background()
ledger := book.NewMemory(book.Config{})

for _, a := range []book.Account{
	{ID: "assets:stripe", Currency: "USD", Normal: book.Debit},
	{ID: "customer:42:credit", Currency: "USD", Normal: book.Credit, NoOverdraft: true},
	{ID: "income:usage", Currency: "USD", Normal: book.Credit},
} {
	if _, err := ledger.Open(ctx, a); err != nil {
		return err
	}
}

// $10.00 paid through Stripe becomes the customer's credit.
_, err := ledger.Post(ctx, book.Transfer{ID: "topup:pi_123", Debit: "assets:stripe",
	Credit: "customer:42:credit", Amount: 1000, Code: "topup"})

// Hold $2.50 while a call runs: the balance stays 1000, 750 is available.
_, err = ledger.Post(ctx, book.Transfer{ID: "hold:call-7", Debit: "customer:42:credit",
	Credit: "income:usage", Amount: 250, Hold: true, Timeout: 10 * time.Minute})

// The call cost $1.75: post that, and return the rest.
_, err = ledger.Capture(ctx, book.Capture{ID: "usage:call-7", HoldID: "hold:call-7", Amount: 175, Code: "usage"})

// 900 is more than the 825 left: ErrInsufficientFunds.
_, err = ledger.Post(ctx, book.Transfer{ID: "usage:call-8", Debit: "customer:42:credit",
	Credit: "income:usage", Amount: 900})
```

The statement of the customer's credit then reads:

```text
topup  +1000 -> 1000
usage   -175 -> 825
```

<p align="center"><a href="https://images.luminyra.dev/luminyra/github/book/demo.webp"><img src="https://images.luminyra.dev/luminyra/github/book/demo.webp" alt="A 1,000-cent top-up leaves 750 cents available during a 250-cent hold. Capturing 175 releases 75 and leaves 825. A 900-cent spend is refused." width="760"></a></p>

## Accounts

`Open` opens an account with an ID, a currency, the side its balance grows on and optional `NoOverdraft` and metadata. Opening it again with the same settings returns it, so open accounts where you first need them; other settings fail with `ErrConflict`.

| Account kind | `Normal` | Grows with |
| --- | --- | --- |
| Assets, such as money at Stripe or in the bank | `Debit` | debits |
| Expenses, such as processing fees | `Debit` | debits |
| Liabilities, such as a customer's prepaid credit | `Credit` | credits |
| Income, such as sales | `Credit` | credits |

An account keeps four totals: posted and pending debits and credits. `Balance` is the posted balance on the normal side. `Held` is what pending holds take from it, and `Available` is `Balance - Held`, or `math.MinInt64` on an overdrawn account where that would leave the int64 range. Pending amounts that would add to the balance count only once they are captured.

Currencies are ISO 4217 codes, such as `USD`, or units of your own, such as `CREDITS`, of up to 16 upper-case letters, digits and underscores. A transfer between accounts of two currencies fails with `ErrCurrency`; exchange through a pair of transfers and an account per currency.

## Transfers

```go
out, err := ledger.Post(ctx,
	book.Transfer{ID: "payment:pi_9", Debit: "assets:stripe", Credit: "income:sales", Amount: 4900, Code: "sale"},
	book.Transfer{ID: "fee:pi_9", Debit: "expenses:fees", Credit: "assets:stripe", Amount: 172, Code: "fee"},
)
```

- `Post` applies a batch in order, each transfer seeing the balances the earlier ones left, and records all of it or none.
- A transfer already recorded under its ID is not applied again. `Post` returns the recorded one in its place, including its original `Seq` and `CreatedAt`, so a retry is safe. Other accounts, amount, currency, code, metadata or hold settings under the same ID fail with `ErrConflict`.
- `ErrNotFound` reports an account that is not open, `ErrInsufficientFunds` an account with `NoOverdraft` that would go below zero, and `ErrInvalid` a transfer that makes no sense, such as a zero amount or one account on both sides.
- `Transfer(ctx, id)` reads a transfer back.

## Holds

A transfer with `Hold: true` moves nothing yet. Its amount sits in the pending totals of both accounts, and counts against the available balance of the one it would take from.

- `Capture` posts all of the hold or part of it as a new transfer under its own ID, and returns the rest. Repeating a capture returns the recorded one.
- `Release` returns the whole hold. Releasing a released or expired hold returns it as it is; a captured one fails with `ErrHoldClosed`.
- A hold with a `Timeout` can no longer be captured once it passes. Run `Expire` periodically, for example with [tick](https://github.com/luminyra/tick), to release such holds and free what they reserve.

```go
sched.Add(tick.Job{
	Name:     "book-expire",
	Schedule: tick.Every(time.Minute),
	Run: func(ctx context.Context) error {
		_, err := ledger.Expire(ctx, 0)
		return err
	},
})
```

## Statements

`Entries(ctx, account, page)` returns an account's entries, one per posted transfer, with the side, the amount and the balance after it. Page forward with `Page.After` set to the last `Seq` you read, or set `Newest` to read backwards from the latest. `Entry.Change(normal)` returns the signed change on the account's normal side.

## Storing it in a database

```go
db, err := cask.Open("pgx", cfg.Database, cask.Config{Dialect: cask.Postgres})
ledger, err := book.New(db, book.Config{})
err = ledger.CreateTables(ctx) // or add ledger.Schema() to your migrations
```

`New` keeps the ledger in three tables, `book_accounts`, `book_transfers` and `book_entries`, named after `Config.Prefix`, which may name a schema, as in `billing.book`. `Schema` returns the DDL for PostgreSQL or SQLite, for your migrations.

Every call joins the cask transaction that its context carries, so a transfer commits or rolls back with the change it records:

```go
err := db.Tx(ctx, func(ctx context.Context) error {
	if err := orders.MarkPaid(ctx, orderID); err != nil {
		return err
	}
	_, err := ledger.Post(ctx, book.Transfer{ID: "order:" + orderID, Debit: "assets:stripe", Credit: "income:sales", Amount: total})
	return err
})
```

## How it works

A transfer locks the rows of its accounts, in the order of their IDs, then checks its ID, the currencies and the overdraft rule, writes the transfer and its two entries, and updates the totals. Transfers of one account queue up behind its row lock, so the check of the available balance and the update that follows cannot interleave with another, and since every transaction locks accounts in the same order, they do not deadlock. The one exception is a capture or release that races the commit of its own hold: it then locks the accounts after the hold, and the database may abort it or the transaction it collides with. A transaction of the ledger's own is retried; in your transaction the error reaches you, so retry the transaction. Transfers of different accounts run side by side.

On SQLite, writers are serialized by the database; open it with one connection. PostgreSQL is the database for a service.

## Development

```sh
make check        # formatting, tidy, vet, go fix, race tests on the memory ledger and SQLite with coverage
make integration  # the SQL suites against a disposable PostgreSQL in Docker
make bench        # posting to the memory ledger
```

`booktest.Run` is the suite that every ledger passes: the memory ledger, SQLite and PostgreSQL, including the concurrency tests.

## License

[MIT](LICENSE)

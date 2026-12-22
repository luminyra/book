package book

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/luminyra/cask"
	"github.com/luminyra/errs"
)

// New returns a ledger that keeps its records in PostgreSQL or SQLite,
// through a github.com/luminyra/cask DB. Create its tables with
// [Ledger.CreateTables], or add [Ledger.Schema] to your migrations.
//
// On PostgreSQL, a transfer locks the rows of its accounts, in the order of
// their IDs, until its transaction ends: transfers of one account queue up,
// and those of different accounts run side by side. SQLite serializes
// writers itself; open it with one connection.
//
// Calls join the transaction that their context carries for db, and
// otherwise run in a transaction of their own.
func New(db *cask.DB, cfg Config) (*Ledger, error) {
	if db == nil {
		return nil, fail(ErrInvalid, "nil cask DB")
	}
	s := &sqlStore{db: db}
	switch d := db.Dialect(); {
	case d.Is(cask.Postgres):
		s.postgres = true
	case d.Is(cask.SQLite):
	default:
		return nil, fail(ErrInvalid, "unsupported dialect %q", d.Name())
	}
	prefix := cmp.Or(cfg.Prefix, "book")
	if !prefixPattern.MatchString(prefix) {
		return nil, fail(ErrInvalid, "table prefix %q", prefix)
	}
	_, base, ok := strings.Cut(prefix, ".")
	if !ok {
		base = prefix
	}
	s.accounts, s.transfers, s.entriesTable, s.index = prefix+"_accounts", prefix+"_transfers", prefix+"_entries", base
	return newLedger(s, cfg), nil
}

var prefixPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// CreateTables creates the tables and indexes of a SQL ledger that do not
// exist. A memory ledger needs none.
func (l *Ledger) CreateTables(ctx context.Context) error {
	s, ok := l.store.(*sqlStore)
	if !ok {
		return nil
	}
	for _, stmt := range s.schema() {
		if _, err := s.db.Conn(ctx).ExecContext(ctx, stmt); err != nil {
			return errs.Wrap(err, "book: create tables")
		}
	}
	return nil
}

type sqlStore struct {
	db                                       *cask.DB
	postgres                                 bool
	accounts, transfers, entriesTable, index string
}

const (
	accountColumns  = "id, currency, normal, no_overdraft, metadata, debits_posted, credits_posted, debits_pending, credits_pending, created_at"
	transferColumns = "seq, id, debit_account, credit_account, amount, currency, hold, timeout_ns, state, hold_id, captured_amount, code, metadata, expires_at, created_at, closed_at"
	entryColumns    = "seq, account, transfer, side, amount, balance, code, created_at"
)

func (s *sqlStore) schema() []string {
	seq, bigint, flag, jsonType, ts := "BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY", "BIGINT", "BOOLEAN", "JSONB", "TIMESTAMPTZ"
	if !s.postgres {
		seq, bigint, flag, jsonType, ts = "INTEGER PRIMARY KEY AUTOINCREMENT", "INTEGER", "INTEGER", "TEXT", "INTEGER"
	}
	return []string{
		// The running totals of each account, which every transfer of
		// the account updates under the row's lock.
		`CREATE TABLE IF NOT EXISTS ` + s.accounts + ` (
	id              TEXT PRIMARY KEY,
	currency        TEXT NOT NULL,
	normal          ` + bigint + ` NOT NULL,
	no_overdraft    ` + flag + ` NOT NULL,
	metadata        ` + jsonType + `,
	debits_posted   ` + bigint + ` NOT NULL DEFAULT 0,
	credits_posted  ` + bigint + ` NOT NULL DEFAULT 0,
	debits_pending  ` + bigint + ` NOT NULL DEFAULT 0,
	credits_pending ` + bigint + ` NOT NULL DEFAULT 0,
	created_at      ` + ts + ` NOT NULL
)`,
		// Transfers, holds and captures, under the IDs that make posting
		// them idempotent.
		`CREATE TABLE IF NOT EXISTS ` + s.transfers + ` (
	seq             ` + seq + `,
	id              TEXT NOT NULL UNIQUE,
	debit_account   TEXT NOT NULL,
	credit_account  TEXT NOT NULL,
	amount          ` + bigint + ` NOT NULL,
	currency        TEXT NOT NULL,
	hold            ` + flag + ` NOT NULL,
	timeout_ns      ` + bigint + ` NOT NULL DEFAULT 0,
	state           TEXT NOT NULL,
	hold_id         TEXT NOT NULL DEFAULT '',
	captured_amount ` + bigint + ` NOT NULL DEFAULT 0,
	code            TEXT NOT NULL DEFAULT '',
	metadata        ` + jsonType + `,
	expires_at      ` + ts + `,
	created_at      ` + ts + ` NOT NULL,
	closed_at       ` + ts + `
)`,
		`CREATE INDEX IF NOT EXISTS ` + s.index + `_transfers_expiry ON ` + s.transfers + ` (expires_at, seq) WHERE state = 'pending' AND expires_at IS NOT NULL`,
		// Each account's statement: one entry per posted transfer, with
		// the balance after it.
		`CREATE TABLE IF NOT EXISTS ` + s.entriesTable + ` (
	seq        ` + seq + `,
	account    TEXT NOT NULL,
	transfer   TEXT NOT NULL,
	side       ` + bigint + ` NOT NULL,
	amount     ` + bigint + ` NOT NULL,
	balance    ` + bigint + ` NOT NULL,
	code       TEXT NOT NULL DEFAULT '',
	created_at ` + ts + ` NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS ` + s.index + `_entries_account ON ` + s.entriesTable + ` (account, seq)`,
	}
}

// update runs fn in the cask transaction of ctx, or in one of its own.
// In the transaction of ctx, it runs fn under a savepoint and rolls back
// to it when fn fails, so that a caller who commits anyway records none of
// fn's writes, as when fn runs in a transaction of its own.
func (s *sqlStore) update(ctx context.Context, fn func(w writer) error) error {
	if tx := s.db.TxOf(ctx); tx != nil {
		if _, err := tx.ExecContext(ctx, "SAVEPOINT book"); err != nil {
			return errs.Wrap(err, "book: savepoint")
		}
		err := fn(&sqlWriter{s: s, ctx: ctx, tx: tx})
		if err != nil {
			if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT book"); rerr != nil {
				return errors.Join(err, errs.Wrap(rerr, "book: roll back to savepoint"))
			}
		}
		if _, rerr := tx.ExecContext(ctx, "RELEASE SAVEPOINT book"); rerr != nil {
			return errors.Join(err, errs.Wrap(rerr, "book: release savepoint"))
		}
		return err
	}
	return s.db.Tx(ctx, func(ctx context.Context) error {
		return fn(&sqlWriter{s: s, ctx: ctx, tx: s.db.TxOf(ctx)})
	})
}

func (s *sqlStore) flagArg(b bool) any {
	if s.postgres {
		return b
	}
	if b {
		return 1
	}
	return 0
}

func (s *sqlStore) metadataArg(m map[string]string) (any, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func (s *sqlStore) account(ctx context.Context, id string) (Account, error) {
	a, err := s.db.Get[accountRow](ctx, `SELECT `+accountColumns+` FROM `+s.accounts+` WHERE id = @id`, cask.Args{"id": id})
	if errors.Is(err, cask.ErrNotFound) {
		return Account{}, fail(ErrNotFound, "account %s", id)
	}
	return a.account(), wrapRead(err, "account", id)
}

func (s *sqlStore) transfer(ctx context.Context, id string) (Transfer, error) {
	t, found, err := s.selectTransfer(ctx, id, "")
	if err == nil && !found {
		return Transfer{}, fail(ErrNotFound, "transfer %s", id)
	}
	return t, err
}

func (s *sqlStore) selectTransfer(ctx context.Context, id, lock string) (Transfer, bool, error) {
	t, err := s.db.Get[transferRow](ctx, `SELECT `+transferColumns+` FROM `+s.transfers+` WHERE id = @id`+lock, cask.Args{"id": id})
	if errors.Is(err, cask.ErrNotFound) {
		return Transfer{}, false, nil
	}
	return t.transfer(), err == nil, wrapRead(err, "transfer", id)
}

// forUpdate locks the rows that a query reads until its transaction ends.
// SQLite serializes writers itself.
func (s *sqlStore) forUpdate() string {
	if s.postgres {
		return " FOR UPDATE"
	}
	return ""
}

func (s *sqlStore) entries(ctx context.Context, account string, after int64, limit int, newest bool) ([]Entry, error) {
	query := `SELECT ` + entryColumns + ` FROM ` + s.entriesTable + ` WHERE account = @account`
	order := " ORDER BY seq"
	if after > 0 {
		if newest {
			query += " AND seq < @after"
		} else {
			query += " AND seq > @after"
		}
	}
	if newest {
		order += " DESC"
	}
	rows, err := s.db.List[entryRow](ctx, query+order+" LIMIT @limit", cask.Args{"account": account, "after": after, "limit": limit})
	out := make([]Entry, len(rows))
	for i, r := range rows {
		out[i] = Entry{Seq: r.Seq, Account: r.Account, Transfer: r.Transfer, Side: r.Side, Amount: r.Amount, Balance: r.Balance,
			Code: r.Code, CreatedAt: r.CreatedAt.Time}
	}
	return out, wrapRead(err, "entries of", account)
}

func (s *sqlStore) expired(ctx context.Context, now time.Time, limit int) ([]string, error) {
	ids, err := s.db.List[string](ctx, `SELECT id FROM `+s.transfers+
		` WHERE state = 'pending' AND expires_at IS NOT NULL AND expires_at <= @now ORDER BY expires_at, seq LIMIT @limit`,
		cask.Args{"now": s.db.Dialect().TimeArg(now), "limit": limit})
	return ids, wrapRead(err, "expired", "holds")
}

func wrapRead(err error, what, id string) error {
	if err == nil {
		return nil
	}
	return errs.Wrap(err, "book: read "+what+" "+id)
}

// sqlWriter writes in one transaction of a SQL store.
type sqlWriter struct {
	s   *sqlStore
	ctx context.Context
	tx  *sql.Tx
}

func (w *sqlWriter) lockAccounts(ids []string) (map[string]Account, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	rows, err := w.s.db.List[accountRow](w.ctx, `SELECT `+accountColumns+` FROM `+w.s.accounts+` WHERE id IN (@ids) ORDER BY id`+w.s.forUpdate(),
		cask.Args{"ids": ids})
	if err != nil {
		return nil, errs.Wrap(err, "book: lock accounts")
	}
	out := make(map[string]Account, len(rows))
	for _, r := range rows {
		out[r.ID] = r.account()
	}
	return out, nil
}

func (w *sqlWriter) createAccount(a Account) (Account, error) {
	metadata, err := w.s.metadataArg(a.Metadata)
	if err != nil {
		return Account{}, err
	}
	_, err = w.tx.ExecContext(w.ctx, w.s.db.Dialect().Rebind(`INSERT INTO `+w.s.accounts+
		` (id, currency, normal, no_overdraft, metadata, created_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`),
		a.ID, a.Currency, int64(a.Normal), w.s.flagArg(a.NoOverdraft), metadata, w.s.db.Dialect().TimeArg(a.CreatedAt))
	if err != nil {
		return Account{}, errs.Wrap(err, "book: open account "+a.ID)
	}
	return w.s.account(w.ctx, a.ID)
}

func (w *sqlWriter) lockTransfer(id string) (Transfer, bool, error) {
	return w.s.selectTransfer(w.ctx, id, w.s.forUpdate())
}

func (w *sqlWriter) readTransfer(id string) (Transfer, bool, error) {
	return w.s.selectTransfer(w.ctx, id, "")
}

func (w *sqlWriter) insertTransfer(t Transfer) (Transfer, error) {
	metadata, err := w.s.metadataArg(t.Metadata)
	if err != nil {
		return Transfer{}, err
	}
	err = w.tx.QueryRowContext(w.ctx, w.s.db.Dialect().Rebind(`INSERT INTO `+w.s.transfers+
		` (id, debit_account, credit_account, amount, currency, hold, timeout_ns, state, hold_id, code, metadata, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`),
		t.ID, t.Debit, t.Credit, t.Amount, t.Currency, w.s.flagArg(t.Hold), int64(t.Timeout), string(t.State), t.HoldID,
		t.Code, metadata, w.s.db.Dialect().TimeArg(t.ExpiresAt), w.s.db.Dialect().TimeArg(t.CreatedAt)).Scan(&t.Seq)
	if err != nil {
		if w.s.db.Dialect().Classify(err) == cask.Conflict {
			return Transfer{}, fail(ErrConflict, "transfer %s is recorded", t.ID)
		}
		return Transfer{}, errs.Wrap(err, "book: record transfer "+t.ID)
	}
	return t, nil
}

func (w *sqlWriter) closeHold(t Transfer) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.db.Dialect().Rebind(`UPDATE `+w.s.transfers+` SET state = ?, captured_amount = ?, closed_at = ? WHERE id = ?`),
		string(t.State), t.CapturedAmount, w.s.db.Dialect().TimeArg(t.ClosedAt), t.ID)
	return errs.Wrap(err, "book: close hold "+t.ID)
}

func (w *sqlWriter) saveTotals(a Account) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.db.Dialect().Rebind(`UPDATE `+w.s.accounts+
		` SET debits_posted = ?, credits_posted = ?, debits_pending = ?, credits_pending = ? WHERE id = ?`),
		a.DebitsPosted, a.CreditsPosted, a.DebitsPending, a.CreditsPending, a.ID)
	return errs.Wrap(err, "book: update account "+a.ID)
}

func (w *sqlWriter) insertEntry(e Entry) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.db.Dialect().Rebind(`INSERT INTO `+w.s.entriesTable+
		` (account, transfer, side, amount, balance, code, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		e.Account, e.Transfer, int64(e.Side), e.Amount, e.Balance, e.Code, w.s.db.Dialect().TimeArg(e.CreatedAt))
	return errs.Wrap(err, "book: record entry of "+e.Transfer)
}

type accountRow struct {
	ID, Currency                                               string
	Normal                                                     Side
	NoOverdraft                                                bool
	Metadata                                                   cask.JSON[map[string]string]
	DebitsPosted, CreditsPosted, DebitsPending, CreditsPending int64
	CreatedAt                                                  cask.Time
}

func (r accountRow) account() Account {
	return Account{ID: r.ID, Currency: r.Currency, Normal: r.Normal, NoOverdraft: r.NoOverdraft, Metadata: cloneMetadata(r.Metadata.V),
		DebitsPosted: r.DebitsPosted, CreditsPosted: r.CreditsPosted, DebitsPending: r.DebitsPending, CreditsPending: r.CreditsPending,
		CreatedAt: r.CreatedAt.Time}
}

type transferRow struct {
	Seq                            int64
	ID                             string
	Debit                          string `db:"debit_account"`
	Credit                         string `db:"credit_account"`
	Amount                         int64
	Currency                       string
	Hold                           bool
	Timeout                        time.Duration `db:"timeout_ns"`
	State                          State
	HoldID                         string
	CapturedAmount                 int64
	Code                           string
	Metadata                       cask.JSON[map[string]string]
	ExpiresAt, CreatedAt, ClosedAt cask.Time
}

func (r transferRow) transfer() Transfer {
	return Transfer{Seq: r.Seq, ID: r.ID, Debit: r.Debit, Credit: r.Credit, Amount: r.Amount, Currency: r.Currency, Hold: r.Hold,
		Timeout: r.Timeout, State: r.State, HoldID: r.HoldID, CapturedAmount: r.CapturedAmount, Code: r.Code,
		Metadata: cloneMetadata(r.Metadata.V), ExpiresAt: r.ExpiresAt.Time, CreatedAt: r.CreatedAt.Time, ClosedAt: r.ClosedAt.Time}
}

type entryRow struct {
	Seq               int64
	Account, Transfer string
	Side              Side
	Amount, Balance   int64
	Code              string
	CreatedAt         cask.Time
}

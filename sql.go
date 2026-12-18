package book

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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
	switch name := db.Dialect().Name(); name {
	case "postgresql":
		s.postgres = true
	case "sqlite":
	default:
		return nil, fail(ErrInvalid, "unsupported dialect %q", name)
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

// rebind turns ? placeholders into $n on PostgreSQL. The statements hold no
// other question marks.
func (s *sqlStore) rebind(query string) string {
	if !s.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (s *sqlStore) timeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	if s.postgres {
		return t
	}
	return t.UnixMicro()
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
	a, err := scanAccount(s.db.Conn(ctx).QueryRowContext(ctx, s.rebind(`SELECT `+accountColumns+` FROM `+s.accounts+` WHERE id = ?`), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, fail(ErrNotFound, "account %s", id)
	}
	return a, wrapRead(err, "account", id)
}

func (s *sqlStore) transfer(ctx context.Context, id string) (Transfer, error) {
	t, err := scanTransfer(s.db.Conn(ctx).QueryRowContext(ctx, s.rebind(`SELECT `+transferColumns+` FROM `+s.transfers+` WHERE id = ?`), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Transfer{}, fail(ErrNotFound, "transfer %s", id)
	}
	return t, wrapRead(err, "transfer", id)
}

func (s *sqlStore) entries(ctx context.Context, account string, after int64, limit int, newest bool) ([]Entry, error) {
	query, args := `SELECT `+entryColumns+` FROM `+s.entriesTable+` WHERE account = ?`, []any{account}
	order := " ORDER BY seq"
	if after > 0 {
		if newest {
			query += " AND seq < ?"
		} else {
			query += " AND seq > ?"
		}
		args = append(args, after)
	}
	if newest {
		order += " DESC"
	}
	rows, err := s.db.Conn(ctx).QueryContext(ctx, s.rebind(query+order+" LIMIT ?"), append(args, limit)...)
	if err != nil {
		return nil, errs.Wrap(err, "book: read entries of "+account)
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.Seq, &e.Account, &e.Transfer, &e.Side, &e.Amount, &e.Balance, &e.Code, dbTime{&e.CreatedAt}); err != nil {
			return nil, errs.Wrap(err, "book: read entries of "+account)
		}
		out = append(out, e)
	}
	return out, wrapRead(rows.Err(), "entries of", account)
}

func (s *sqlStore) expired(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.db.Conn(ctx).QueryContext(ctx, s.rebind(`SELECT id FROM `+s.transfers+
		` WHERE state = 'pending' AND expires_at IS NOT NULL AND expires_at <= ? ORDER BY expires_at, seq LIMIT ?`), s.timeArg(now), limit)
	if err != nil {
		return nil, errs.Wrap(err, "book: read expired holds")
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errs.Wrap(err, "book: read expired holds")
		}
		ids = append(ids, id)
	}
	return ids, wrapRead(rows.Err(), "expired", "holds")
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
	query := `SELECT ` + accountColumns + ` FROM ` + w.s.accounts + ` WHERE id IN (?` + strings.Repeat(", ?", len(ids)-1) + `) ORDER BY id`
	if w.s.postgres {
		query += " FOR UPDATE"
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := w.tx.QueryContext(w.ctx, w.s.rebind(query), args...)
	if err != nil {
		return nil, errs.Wrap(err, "book: lock accounts")
	}
	defer rows.Close()
	out := map[string]Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, errs.Wrap(err, "book: lock accounts")
		}
		out[a.ID] = a
	}
	return out, wrapRead(rows.Err(), "accounts", strings.Join(ids, ", "))
}

func (w *sqlWriter) createAccount(a Account) (Account, error) {
	metadata, err := w.s.metadataArg(a.Metadata)
	if err != nil {
		return Account{}, err
	}
	_, err = w.tx.ExecContext(w.ctx, w.s.rebind(`INSERT INTO `+w.s.accounts+
		` (id, currency, normal, no_overdraft, metadata, created_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`),
		a.ID, a.Currency, int64(a.Normal), w.s.flagArg(a.NoOverdraft), metadata, w.s.timeArg(a.CreatedAt))
	if err != nil {
		return Account{}, errs.Wrap(err, "book: open account "+a.ID)
	}
	got, err := scanAccount(w.tx.QueryRowContext(w.ctx, w.s.rebind(`SELECT `+accountColumns+` FROM `+w.s.accounts+` WHERE id = ?`), a.ID))
	return got, wrapRead(err, "account", a.ID)
}

func (w *sqlWriter) lockTransfer(id string) (Transfer, bool, error) {
	return w.selectTransfer(id, true)
}

func (w *sqlWriter) readTransfer(id string) (Transfer, bool, error) {
	return w.selectTransfer(id, false)
}

func (w *sqlWriter) selectTransfer(id string, lock bool) (Transfer, bool, error) {
	query := `SELECT ` + transferColumns + ` FROM ` + w.s.transfers + ` WHERE id = ?`
	if lock && w.s.postgres {
		query += " FOR UPDATE"
	}
	t, err := scanTransfer(w.tx.QueryRowContext(w.ctx, w.s.rebind(query), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Transfer{}, false, nil
	}
	if err != nil {
		return Transfer{}, false, wrapRead(err, "transfer", id)
	}
	return t, true, nil
}

func (w *sqlWriter) insertTransfer(t Transfer) (Transfer, error) {
	metadata, err := w.s.metadataArg(t.Metadata)
	if err != nil {
		return Transfer{}, err
	}
	err = w.tx.QueryRowContext(w.ctx, w.s.rebind(`INSERT INTO `+w.s.transfers+
		` (id, debit_account, credit_account, amount, currency, hold, timeout_ns, state, hold_id, code, metadata, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`),
		t.ID, t.Debit, t.Credit, t.Amount, t.Currency, w.s.flagArg(t.Hold), int64(t.Timeout), string(t.State), t.HoldID,
		t.Code, metadata, w.s.timeArg(t.ExpiresAt), w.s.timeArg(t.CreatedAt)).Scan(&t.Seq)
	if err != nil {
		if w.s.uniqueViolation(err) {
			return Transfer{}, fail(ErrConflict, "transfer %s is recorded", t.ID)
		}
		return Transfer{}, errs.Wrap(err, "book: record transfer "+t.ID)
	}
	return t, nil
}

// uniqueViolation reports a duplicate transfer ID that a concurrent
// transaction committed first. The writer runs statements on the *sql.Tx
// itself, so driver errors do not pass through cask, which would classify
// them as cask.ErrConflict and does not export its classification; this
// repeats it.
func (s *sqlStore) uniqueViolation(err error) bool {
	type sqlState interface {
		error
		SQLState() string
	}
	if e, ok := errors.AsType[sqlState](err); ok {
		return e.SQLState() == "23505"
	}
	type sqliteCode interface {
		error
		Code() int
	}
	if e, ok := errors.AsType[sqliteCode](err); ok {
		return e.Code() == 2067 || e.Code() == 1555 // SQLITE_CONSTRAINT_UNIQUE, _PRIMARYKEY
	}
	return false
}

func (w *sqlWriter) closeHold(t Transfer) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.rebind(`UPDATE `+w.s.transfers+` SET state = ?, captured_amount = ?, closed_at = ? WHERE id = ?`),
		string(t.State), t.CapturedAmount, w.s.timeArg(t.ClosedAt), t.ID)
	return errs.Wrap(err, "book: close hold "+t.ID)
}

func (w *sqlWriter) saveTotals(a Account) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.rebind(`UPDATE `+w.s.accounts+
		` SET debits_posted = ?, credits_posted = ?, debits_pending = ?, credits_pending = ? WHERE id = ?`),
		a.DebitsPosted, a.CreditsPosted, a.DebitsPending, a.CreditsPending, a.ID)
	return errs.Wrap(err, "book: update account "+a.ID)
}

func (w *sqlWriter) insertEntry(e Entry) error {
	_, err := w.tx.ExecContext(w.ctx, w.s.rebind(`INSERT INTO `+w.s.entriesTable+
		` (account, transfer, side, amount, balance, code, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		e.Account, e.Transfer, int64(e.Side), e.Amount, e.Balance, e.Code, w.s.timeArg(e.CreatedAt))
	return errs.Wrap(err, "book: record entry of "+e.Transfer)
}

type rowScanner interface{ Scan(dest ...any) error }

func scanAccount(row rowScanner) (Account, error) {
	var a Account
	var metadata []byte
	err := row.Scan(&a.ID, &a.Currency, &a.Normal, &a.NoOverdraft, &metadata,
		&a.DebitsPosted, &a.CreditsPosted, &a.DebitsPending, &a.CreditsPending, dbTime{&a.CreatedAt})
	if err == nil {
		a.Metadata, err = decodeMetadata(metadata)
	}
	return a, err
}

func scanTransfer(row rowScanner) (Transfer, error) {
	var t Transfer
	var metadata []byte
	var state string
	var timeout int64
	err := row.Scan(&t.Seq, &t.ID, &t.Debit, &t.Credit, &t.Amount, &t.Currency, &t.Hold, &timeout, &state, &t.HoldID,
		&t.CapturedAmount, &t.Code, &metadata, dbTime{&t.ExpiresAt}, dbTime{&t.CreatedAt}, dbTime{&t.ClosedAt})
	t.State, t.Timeout = State(state), time.Duration(timeout)
	if err == nil {
		t.Metadata, err = decodeMetadata(metadata)
	}
	return t, err
}

func decodeMetadata(b []byte) (map[string]string, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	return cloneMetadata(m), nil
}

// dbTime scans a TIMESTAMPTZ or a SQLite integer of microseconds, in UTC.
type dbTime struct{ t *time.Time }

func (d dbTime) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*d.t = time.Time{}
	case time.Time:
		*d.t = v.UTC()
	case int64:
		*d.t = time.UnixMicro(v).UTC()
	default:
		return fmt.Errorf("book: cannot scan %T into a time", src)
	}
	return nil
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Stephen-Kamau/ledger-wallet/core"
)

const rfc3339 = time.RFC3339Nano

// InTx runs fn inside a single BEGIN IMMEDIATE write transaction (via the DSN's
// _txlock=immediate), committing on success and rolling back on any error. This is
// the serialization primitive of §5: the write lock is held for the whole closure,
// so FindTransferByKey + Balance + InsertTransfer are atomic with respect to every
// other writer.
func (s *Store) InTx(ctx context.Context, fn func(tx core.Tx) error) error {
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	// Resolved UNDER the write lock, from the transaction's own connection - not
	// before BeginTx, which is where it used to be.
	//
	// The ordering is the whole guarantee. A probe outside the transaction answers a
	// question about a schema the transaction has not yet locked: between the answer
	// and BEGIN IMMEDIATE another process can commit migration 0005, and the
	// transaction then runs its freeze check through the legacy reader, whose literal
	// empty-string status core defines as ACTIVE. A frozen account is debited, and no
	// amount of re-probing on the NEXT call closes it, because the stale answer
	// governs a decision made inside THIS one.
	//
	// Resolving it after BEGIN IMMEDIATE leaves no such interval. 0005 is an ALTER,
	// so it needs the write lock this transaction already holds; a migration either
	// committed before our BEGIN - in which case the probe sees it - or it is blocked
	// until our COMMIT, in which case the database carried no status column at any
	// instant of our transaction and the legacy reader is correct for the whole of it.
	// There is no third interleaving. The answer is not merely fresh, it is pinned
	// for the transaction's lifetime by the same lock that makes the transfer atomic.
	//
	// A failure to resolve it still stops the transaction: the freeze check depends on
	// this answer, so a transaction begun without it is a transaction whose guard is
	// guessing.
	hasStatus, err := accountStatusColumn(ctx, s.db, sqlTx)
	if err != nil {
		_ = sqlTx.Rollback()
		return err
	}
	if err := fn(guardedTxn{txn: &txn{tx: sqlTx, ctx: ctx}, hasStatus: hasStatus}); err != nil {
		_ = sqlTx.Rollback()
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// GetAccount reads an account outside a write transaction (read-only path). The
// schema answer and the row come from the same snapshot (see readWithSchema), so the
// reader selected is the reader the row was read with.
func (s *Store) GetAccount(ctx context.Context, id core.AccountID) (core.Account, error) {
	var out core.Account
	err := s.readWithSchema(ctx, func(q schemaQuerier, hasStatus bool) error {
		a, serr := scanAccount(q.QueryRowContext(ctx, selectAccountSQL(hasStatus), string(id)))
		out = a
		return serr
	})
	if err != nil {
		return core.Account{}, err
	}
	return out, nil
}

// AccountsByOwner returns every account owned by a principal (R20, D-C1), ordered
// by creation for a stable view.
func (s *Store) AccountsByOwner(ctx context.Context, owner core.PrincipalID) ([]core.Account, error) {
	var out []core.Account
	err := s.readWithSchema(ctx, func(q schemaQuerier, hasStatus bool) error {
		rows, qerr := q.QueryContext(ctx, accountsByOwnerSQL(hasStatus), string(owner))
		if qerr != nil {
			return fmt.Errorf("accounts by owner: %w", qerr)
		}
		defer rows.Close()

		for rows.Next() {
			a, serr := scanAccountRows(rows)
			if serr != nil {
				return serr
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Balance returns the derived balance (sum of postings) for an account (R10). It
// returns ErrAccountNotFound for an unknown account so a read of a missing account
// is distinguishable from a real zero balance.
func (s *Store) Balance(ctx context.Context, id core.AccountID) (core.Amount, error) {
	if _, err := s.GetAccount(ctx, id); err != nil {
		return 0, err
	}
	return balance(ctx, s.db, id)
}

// Statement returns the account's postings keyset-paged on seq (R12).
func (s *Store) Statement(ctx context.Context, id core.AccountID, page core.Page) (core.StatementPage, error) {
	if _, err := s.GetAccount(ctx, id); err != nil {
		return core.StatementPage{}, err
	}
	limit := page.Limit
	if limit <= 0 {
		limit = 50
	}
	// Fetch one extra to detect HasMore without a second query.
	rows, err := s.db.QueryContext(ctx, selectStatement, string(id), page.AfterSeq, limit+1)
	if err != nil {
		return core.StatementPage{}, fmt.Errorf("statement: %w", err)
	}
	defer rows.Close()

	var postings []core.Posting
	for rows.Next() {
		p, serr := scanPosting(rows)
		if serr != nil {
			return core.StatementPage{}, serr
		}
		postings = append(postings, p)
	}
	if err := rows.Err(); err != nil {
		return core.StatementPage{}, err
	}

	out := core.StatementPage{}
	if len(postings) > limit {
		out.HasMore = true
		postings = postings[:limit]
	}
	out.Postings = postings
	if n := len(postings); n > 0 {
		out.NextAfterSeq = postings[n-1].Seq
	} else {
		out.NextAfterSeq = page.AfterSeq
	}
	return out, nil
}

// ListCurrencies returns the currency reference rows (migration 0002), ordered by
// code. Read-only path; the table is seeded by the migrator, not this adapter's
// embeddedSchema, so this reads whatever the migrated DB holds.
func (s *Store) ListCurrencies(ctx context.Context) ([]core.CurrencyMeta, error) {
	rows, err := s.db.QueryContext(ctx, selectCurrencies)
	if err != nil {
		return nil, fmt.Errorf("list currencies: %w", err)
	}
	defer rows.Close()

	var out []core.CurrencyMeta
	for rows.Next() {
		var c core.CurrencyMeta
		if err := rows.Scan(&c.Code, &c.MinorUnit, &c.Symbol); err != nil {
			return nil, fmt.Errorf("scan currency: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- shared query helpers -------------------------------------------------------

const (
	selectAccount = `SELECT id, owner, currency, allow_negative, status, created_at
	                 FROM accounts WHERE id = ?`
	selectAccountsByOwner = `SELECT id, owner, currency, allow_negative, status, created_at
	                         FROM accounts WHERE owner = ? ORDER BY created_at, id`
	// The legacy forms are the same SELECT against a schema that predates the freeze
	// column, with a literal standing in for it so ONE scanner serves both. The
	// literal is the empty string, which core defines as active - exactly how an
	// un-migrated ledger should read.
	selectAccountLegacy = `SELECT id, owner, currency, allow_negative, '' AS status, created_at
	                       FROM accounts WHERE id = ?`
	selectAccountsByOwnerLegacy = `SELECT id, owner, currency, allow_negative, '' AS status, created_at
	                               FROM accounts WHERE owner = ? ORDER BY created_at, id`
	updateAccountStatus = `UPDATE accounts SET status = ? WHERE id = ?`
	// The freeze check's read: one column, no timestamp, no allocation beyond the
	// string. The legacy form keeps the existence check - an unknown account must
	// still be ErrAccountNotFound - while reporting the zero status, which is active.
	selectAccountStatus       = `SELECT status FROM accounts WHERE id = ?`
	selectAccountStatusLegacy = `SELECT '' FROM accounts WHERE id = ?`
	// countAccountStatusColumn is conclusive only when the accounts table exists:
	// columns is 0 for a table that is not there yet, which is a DIFFERENT answer
	// from "the table is there and has no status column".
	countAccountStatusColumn = `SELECT COUNT(*), COALESCE(SUM(name = 'status'), 0)
	                            FROM pragma_table_info('accounts')`
	sumPostings     = `SELECT COALESCE(SUM(amount), 0) FROM postings WHERE account_id = ?`
	selectStatement = `SELECT id, transfer_id, account_id, amount, currency, seq, created_at
	                   FROM postings WHERE account_id = ? AND seq > ?
	                   ORDER BY seq ASC LIMIT ?`
	selectCurrencies = `SELECT code, minor_unit, symbol FROM currencies ORDER BY code`
)

// rowScanner abstracts *sql.Row and *sql.Rows for the account scanners.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccount(row rowScanner) (core.Account, error) {
	a, err := scanAccountRows(row)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Account{}, core.ErrAccountNotFound
	}
	return a, err
}

func scanAccountRows(row rowScanner) (core.Account, error) {
	var (
		a            core.Account
		id, owner    string
		currency     string
		allowNeg     int64
		status       sql.NullString
		createdAtStr string
	)
	// status is scanned as nullable even though the column is NOT NULL DEFAULT
	// 'active': a NULL from a differently-written migration must read as the zero
	// value, which core defines as active, rather than fail the whole account read.
	if err := row.Scan(&id, &owner, &currency, &allowNeg, &status, &createdAtStr); err != nil {
		return core.Account{}, err
	}
	ts, err := time.Parse(rfc3339, createdAtStr)
	if err != nil {
		return core.Account{}, fmt.Errorf("parse created_at: %w", err)
	}
	a.ID = core.AccountID(id)
	a.Owner = core.PrincipalID(owner)
	a.Currency = core.Currency(currency)
	a.AllowNegative = allowNeg != 0
	// The RAW stored value, not a normalised one: an operator inspecting a frozen
	// account should see what the row actually holds. core.AccountStatus.IsFrozen is
	// what decides, and it fails closed on a value core does not recognise.
	if status.Valid {
		a.Status = core.AccountStatus(status.String)
	}
	a.CreatedAt = ts
	return a, nil
}

func scanPosting(row rowScanner) (core.Posting, error) {
	var (
		p                       core.Posting
		id, transferID, account string
		amount, seq             int64
		currency, createdAtStr  string
	)
	if err := row.Scan(&id, &transferID, &account, &amount, &currency, &seq, &createdAtStr); err != nil {
		return core.Posting{}, err
	}
	ts, err := time.Parse(rfc3339, createdAtStr)
	if err != nil {
		return core.Posting{}, fmt.Errorf("parse created_at: %w", err)
	}
	p.ID = id
	p.TransferID = transferID
	p.Account = core.AccountID(account)
	p.Amount = core.Amount(amount)
	p.Currency = core.Currency(currency)
	p.Seq = seq
	p.CreatedAt = ts
	return p, nil
}

// querier is satisfied by both *sql.DB and *sql.Tx so balance() serves the
// read-only path and the in-transaction live read with one implementation.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func balance(ctx context.Context, q querier, id core.AccountID) (core.Amount, error) {
	var sum int64
	if err := q.QueryRowContext(ctx, sumPostings, string(id)).Scan(&sum); err != nil {
		return 0, fmt.Errorf("balance sum: %w", err)
	}
	return core.Amount(sum), nil
}

// --- account status: the freeze column ------------------------------------------

// accountStatusPresent records the per-*sql.DB handles that have been SEEN to carry
// accounts.status, so the check costs one map read per account query rather than a
// PRAGMA round trip on the hot read path.
//
// Only the POSITIVE answer is remembered, and the asymmetry is the whole point. The
// column's presence is monotonic - the schema only ever gains it, migration 0005 is
// additive and nothing drops it - so "present" stays true for the life of the handle
// and is safe to cache. "Absent" is not monotonic: a process serving a pre-0005
// database while another applies 0005 holds an answer that has since become wrong,
// and caching it would keep that process selecting the legacy reader, whose literal
// empty-string status core defines as active. The longest-running process would then
// be the one that debits frozen accounts. The cost of re-asking is a PRAGMA per
// account query on a pre-0005 database only - the migrated case, which is every
// normal one, caches on its first call and never probes again.
//
// The adapter does NOT create the column. migrations/ is the single schema source
// for the running server, and the adapter's embeddedSchema is the standalone one for
// its own tests; both are outside this stream's claim. An ALTER issued from here was
// tried and is the wrong answer: it makes an adapter-touched database diverge from a
// freshly migrated one, which tests/migrations_test.go TestR16_BootstrapParity
// detects immediately. Detect, never create.
var accountStatusPresent sync.Map // *sql.DB -> struct{}

// accountStatusColumn reports whether accounts carries the status column, and FAILS
// CLOSED on not knowing.
//
// There are three answers, not two, and the defect this shape forecloses was
// collapsing the third into the second:
//
//   - present: use the status reader, and remember it (see accountStatusPresent).
//   - absent, conclusively: the accounts table is there and has no status column, so
//     the legacy reader is correct for it. Never remembered.
//   - UNKNOWN: the probe itself failed, or the accounts table does not exist yet (the
//     server opens with OpenRaw and migrates afterwards, so columns == 0 is "ask me
//     later", not "no such column"). An error is returned and every caller aborts.
//     Selecting the legacy reader here would report a frozen account as active on the
//     strength of a query that did not run.
// The probe runs against q, which is the caller's own transaction wherever one is
// open, so the answer belongs to the same lock or snapshot as the queries it selects.
// db is the cache key only - presence is a property of the database, not of the
// handle, and caching it against the pool outlives any one transaction.
func accountStatusColumn(ctx context.Context, db *sql.DB, q schemaQuerier) (bool, error) {
	if _, ok := accountStatusPresent.Load(db); ok {
		return true, nil
	}
	var columns, statusColumns int
	if err := q.QueryRowContext(ctx, countAccountStatusColumn).Scan(&columns, &statusColumns); err != nil {
		return false, fmt.Errorf("account status column probe: %w", err)
	}
	if columns == 0 {
		return false, errAccountsTableMissing
	}
	if statusColumns == 0 {
		return false, nil // conclusive, and not cached: 0005 may still be applied
	}
	accountStatusPresent.Store(db, struct{}{})
	return true, nil
}

// schemaQuerier is the read surface the schema probe and the account reads share.
// Both *sql.DB and *sql.Tx satisfy it, which is what lets ONE probe serve the
// pooled read path and the transaction that must probe under its own lock.
type schemaQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// readWithSchema runs a read whose SQL depends on the schema answer, with the answer
// and the read taken from the SAME view of the database.
//
// The same TOCTOU that InTx closes under the write lock exists on the read path in a
// milder form: probe, migration commits, read - and the legacy reader reports a now
// frozen account as active. A read is entitled to be point-in-time, but it is not
// entitled to report a state that held at NO point in time, which a probe from one
// instant and a row from another can do.
//
// The common case costs nothing. accounts.status is monotonic, so a handle that has
// SEEN the column goes straight to the pool with no transaction at all - which is
// every migrated database after its first account query. Only a handle still being
// told "no status column" pays for a snapshot, and that is the pre-0005 window this
// whole mechanism exists to survive.
func (s *Store) readWithSchema(ctx context.Context, fn func(q schemaQuerier, hasStatus bool) error) error {
	if _, ok := accountStatusPresent.Load(s.db); ok {
		return fn(s.db, true)
	}
	// A deferred (read-only) transaction: it takes no write lock, so it never blocks
	// a writer or a migration, and in WAL it pins one snapshot for its lifetime.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin schema snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // read-only: nothing to commit
	hasStatus, err := accountStatusColumn(ctx, s.db, tx)
	if err != nil {
		return err
	}
	return fn(tx, hasStatus)
}

// errAccountsTableMissing is the UNKNOWN answer for a database whose accounts table
// has not been created yet. It is an error rather than "legacy" because the question
// has no answer at all in that window - and every money path that could act on a
// wrong answer is refused until it does.
var errAccountsTableMissing = errors.New("accounts table does not exist yet")

// selectAccountSQL picks the account read for the schema actually in front of us.
func selectAccountSQL(hasStatus bool) string {
	if hasStatus {
		return selectAccount
	}
	return selectAccountLegacy
}

// accountsByOwnerSQL is selectAccountSQL's sibling for the owner listing.
func accountsByOwnerSQL(hasStatus bool) string {
	if hasStatus {
		return selectAccountsByOwner
	}
	return selectAccountsByOwnerLegacy
}

// guardedTxn is the adapter's transactional surface: *txn plus the two things this
// stream adds at the storage layer. It is what InTx hands every closure, so neither
// addition can be bypassed by a caller that gets a Tx some other way.
type guardedTxn struct {
	*txn
	// hasStatus is resolved once per transaction, outside it, from the schema the
	// database actually carries.
	hasStatus bool
}

// GetAccount overrides the embedded read for the ONE case the embedded form cannot
// serve: a schema that predates the status column, where selecting it would fail.
// On a migrated database this override and the embedded method issue the same query.
func (g guardedTxn) GetAccount(id core.AccountID) (core.Account, error) {
	if g.hasStatus {
		return g.txn.GetAccount(id)
	}
	return scanAccount(g.tx.QueryRowContext(g.ctx, selectAccountLegacy, string(id)))
}

// SetAccountStatus writes an account's status under the held write lock, satisfying
// core.AccountStatusWriter. It normalises before writing so the column only ever
// holds a value core recognises, and it is idempotent by construction: writing the
// status a row already carries is a no-op UPDATE.
func (g guardedTxn) SetAccountStatus(id core.AccountID, status core.AccountStatus) error {
	if !g.hasStatus {
		// The schema cannot hold a status, so there is nothing to write and a
		// success here would report an account as frozen that every money path
		// still treats as active. Refuse; core turns this into ErrFreezeUnsupported
		// for the caller.
		return core.ErrFreezeUnsupported
	}
	res, err := g.tx.ExecContext(g.ctx, updateAccountStatus, string(status.Normalised()), string(id))
	if err != nil {
		return fmt.Errorf("set account status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set account status rows: %w", err)
	}
	if n == 0 {
		// No row matched: the account does not exist. The engine checks this first,
		// so reaching here means the row vanished under the write lock, which cannot
		// happen - but reporting it as a successful freeze would be the worst
		// available answer.
		return core.ErrAccountNotFound
	}
	return nil
}

// AccountStatus reads just the status column under the held write lock, satisfying
// core.AccountStatusReader - the cheap read the freeze check makes once per leg.
func (g guardedTxn) AccountStatus(id core.AccountID) (core.AccountStatus, error) {
	query := selectAccountStatusLegacy
	if g.hasStatus {
		query = selectAccountStatus
	}
	var status string
	err := g.tx.QueryRowContext(g.ctx, query, string(id)).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrAccountNotFound
	}
	if err != nil {
		return "", fmt.Errorf("account status: %w", err)
	}
	return core.AccountStatus(status), nil
}

// InsertTransfer is the C-3 replay backstop (deferred at build-v1). The engine's own
// FindTransferByKey replay is the normal path, and BEGIN IMMEDIATE makes it atomic
// with this insert, so the UNIQUE (owner, idempotency_key) constraint firing means
// the lookup and the constraint disagreed. The constraint is the authority, and this
// is the layer that owns it: read the row it protected and hand it back as a replay,
// so the retry returns the ORIGINAL transfer instead of a 500.
//
// Nothing is posted twice. The transfer INSERT is the statement that failed, and the
// postings loop is inside the call that returned the error, so not one posting row
// was reached; SQLite's default ON CONFLICT ABORT rolls back that single statement
// and leaves the enclosing transaction usable for the read below.
func (g guardedTxn) InsertTransfer(tr core.Transfer) error {
	err := g.txn.InsertTransfer(tr)
	if err == nil || !isIdempotencyViolation(err) {
		return err
	}
	existing, ok, ferr := g.txn.FindTransferByKey(tr.Owner, tr.IdempotencyKey)
	if ferr != nil {
		return ferr
	}
	if !ok {
		// The constraint fired but the row is not there to read. That is a violation
		// this backstop cannot explain, so it surfaces the original error rather than
		// inventing a replay.
		return err
	}
	return &core.ReplayedTransferError{Existing: existing}
}

// isIdempotencyViolation matches ONLY the (owner, idempotency_key) UNIQUE violation
// on transfers. It is deliberately narrow: a transfers primary-key collision, a
// postings seq collision or a foreign-key failure are all different defects and must
// keep surfacing as errors, not be laundered into a replay. The driver reports the
// violated index by column list, and the error arrives wrapped by the insert, so the
// match is on the message rather than on a sentinel.
func isIdempotencyViolation(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		strings.Contains(msg, "transfers.idempotency_key")
}

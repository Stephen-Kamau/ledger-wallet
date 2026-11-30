package core

import "context"

// Store is the storage-agnostic port (00-core.md §4b). core NEVER imports a DB
// driver; it talks only to Store. InTx is the serialization primitive (§5): the
// SQLite adapter runs fn inside a single BEGIN IMMEDIATE write transaction, so
// every read fn makes is held under the write lock and the whole closure commits
// or rolls back atomically.
type Store interface {
	InTx(ctx context.Context, fn func(tx Tx) error) error

	// Read-only paths (may run outside a write tx).
	GetAccount(ctx context.Context, id AccountID) (Account, error)
	AccountsByOwner(ctx context.Context, owner PrincipalID) ([]Account, error)
	Balance(ctx context.Context, id AccountID) (Amount, error)
	Statement(ctx context.Context, id AccountID, page Page) (StatementPage, error)
	ListCurrencies(ctx context.Context) ([]CurrencyMeta, error)
	// ActiveHoldsTotal sums the amounts of an account's active holds (read-only).
	ActiveHoldsTotal(ctx context.Context, id AccountID) (Amount, error)
}

// Tx is the transactional surface. It exposes INSERTs and reads but DELIBERATELY
// NO update or delete of postings - append-only (R5) is enforced by the absence of
// a code path, not by convention. InsertTransfer writes the transfer row and all
// its postings in one call (assigning each posting's seq as MAX(seq)+1 per account
// under the write lock, D-B1) so the adapter keeps them in one SQL transaction
// frame.
type Tx interface {
	GetAccount(id AccountID) (Account, error)
	Balance(id AccountID) (Amount, error) // live, under the write lock
	InsertAccount(a Account) error
	FindTransferByKey(owner PrincipalID, key string) (Transfer, bool, error) // R4 lookup
	InsertTransfer(t Transfer) error                                         // writes transfer + postings atomically

	// FindTransferByID loads a transfer and its postings by id, under the write
	// lock. Reversal needs it twice: to read the entry being compensated, and to
	// detect an existing compensating entry by its derived id (see core/reversal.go).
	// Still no update or delete - append-only (R5) is unchanged.
	FindTransferByID(id string) (Transfer, bool, error)

	// FindTransferByPostingID loads the transfer a POSTING belongs to. A statement
	// row is a posting, so this is how a reversal driven from the UI resolves the
	// entry it is correcting (see core/reversal.go). Read-only, like its sibling.
	FindTransferByPostingID(postingID string) (Transfer, bool, error)

	// Hold surface. ActiveHoldsTotal is the live reserved sum under the write lock;
	// FindHoldByKey is the idempotency lookup; GetHold loads a hold for release.
	ActiveHoldsTotal(id AccountID) (Amount, error)
	FindHoldByKey(owner PrincipalID, key string) (Hold, bool, error)
	InsertHold(h Hold) error
	GetHold(id HoldID) (Hold, bool, error)
	ReleaseHold(id HoldID) error // marks the hold inactive (idempotent on an active hold)
}

// AccountStatusWriter is an OPTIONAL capability of a Tx: persisting an account's
// status (freeze/unfreeze). It is a separate interface rather than a method on Tx
// deliberately. Tx is implemented by the SQLite adapter AND by in-memory fakes in
// other packages' test suites; adding a method to Tx breaks every one of them at
// once, and a storage layer that cannot persist a status is not a storage layer
// that should silently pretend an account is frozen.
//
// The failure mode is safe in the only direction that matters: a Tx that does not
// implement this returns ErrFreezeUnsupported from FreezeAccount, so NOTHING is
// ever reported as frozen that is not actually frozen. It cannot cause a frozen
// account to be treated as active, because the enforcement path reads
// Account.Status and never this interface.
type AccountStatusWriter interface {
	// SetAccountStatus writes status for id under the held write lock. It is
	// idempotent: writing the status an account already has is a no-op success.
	SetAccountStatus(id AccountID, status AccountStatus) error
}

// AccountStatusReader is an OPTIONAL capability of a Tx: reading an account's status
// WITHOUT reading the whole account row. The freeze check runs once per leg inside
// the write transaction, so it is on the hot money path, and a full account read
// there costs a timestamp parse per leg for one column.
//
// Like AccountStatusWriter it is optional rather than a method on Tx, so fakes in
// other packages keep compiling; the guard falls back to GetAccount, which every Tx
// has. An implementation MUST report ErrAccountNotFound for an unknown account, so
// the fallback and the fast path agree on more than the status.
type AccountStatusReader interface {
	AccountStatus(id AccountID) (AccountStatus, error)
}

// ErrFreezeUnsupported - the configured storage cannot persist an account status,
// so a freeze would be a lie. An operational misconfiguration, not a caller error:
// api should surface it as a 500, not a 4xx.
var ErrFreezeUnsupported = &LedgerError{Code: "freeze_unsupported", Message: "storage does not support account status"}

// ReplayedTransferError is returned by a Tx.InsertTransfer implementation when the
// insert collided with the (owner, idempotency_key) UNIQUE constraint and the row
// that already exists has been read back. It carries that transfer so the caller
// returns the ORIGINAL result rather than a 500 - the C-3 replay backstop, at the
// layer that owns the constraint.
//
// It is an error rather than a return value because Tx.InsertTransfer's signature is
// implemented by fakes in three packages; widening it would break all of them. A
// caller that does NOT unwrap it still degrades sanely: Is reports it as
// ErrIdempotencyConflict, which api already maps to 409, rather than an unmapped 500.
type ReplayedTransferError struct {
	// Existing is the transfer the constraint protected, with its postings.
	Existing Transfer
}

func (e *ReplayedTransferError) Error() string {
	return "idempotency key already posted as transfer " + e.Existing.ID
}

// Is makes an unhandled replay degrade to the idempotency conflict code (409) in
// api's errors.Is table instead of falling through to the typed 500 fallback.
func (e *ReplayedTransferError) Is(target error) bool {
	t, ok := target.(*LedgerError)
	return ok && t.Code == ErrIdempotencyConflict.Code
}

// --- freeze enforcement chokepoint -----------------------------------------------

// freezeGuard wraps a Store so EVERY money-moving write passes the frozen check,
// whichever engine path reaches it. The pre-transaction checks in Transfer and
// PlaceHold are the fast, caller-visible refusals; this is the invariant. It sits
// here, in core, and not in the api layer or the adapter, because a direct core
// caller must not be able to move money out of a frozen account, and because a rule
// enforced one layer above the data is a rule the next caller does not know about.
//
// It is applied in New, so every Ledger built through the only constructor has it.
type freezeGuard struct{ Store }

// InTx hands the closure a Tx whose write methods refuse frozen accounts.
func (g freezeGuard) InTx(ctx context.Context, fn func(tx Tx) error) error {
	return g.Store.InTx(ctx, func(tx Tx) error { return fn(freezeGuardTx{tx}) })
}

// freezeGuardTx refuses the two writes that move or reserve money - InsertTransfer
// and InsertHold - when any account they touch is frozen. Reads pass through
// untouched (a frozen account stays inspectable), and so does ReleaseHold: releasing
// a reservation posts nothing and only frees funds the account still cannot spend.
type freezeGuardTx struct{ Tx }

// InsertTransfer refuses when ANY leg's account is frozen - the debited and the
// credited one. Checked per leg rather than per from/to so an entry with more than
// two legs is covered by the same code.
func (g freezeGuardTx) InsertTransfer(t Transfer) error {
	seen := make(map[AccountID]struct{}, len(t.Postings))
	for _, p := range t.Postings {
		if _, done := seen[p.Account]; done {
			continue
		}
		seen[p.Account] = struct{}{}
		if err := g.assertActive(p.Account); err != nil {
			return err
		}
	}
	return g.Tx.InsertTransfer(t)
}

// InsertHold refuses a reservation on a frozen account: a hold is the first half of
// moving money, and allowing it would let a freeze be worked around by reserving
// first and freezing after.
func (g freezeGuardTx) InsertHold(h Hold) error {
	if err := g.assertActive(h.Account); err != nil {
		return err
	}
	return g.Tx.InsertHold(h)
}

// SetAccountStatus forwards the optional capability through the wrapper. Embedding
// an interface promotes only that interface's methods, so without this the guard
// would hide a storage layer that CAN persist a status.
func (g freezeGuardTx) SetAccountStatus(id AccountID, status AccountStatus) error {
	w, ok := g.Tx.(AccountStatusWriter)
	if !ok {
		return ErrFreezeUnsupported
	}
	return w.SetAccountStatus(id, status)
}

// assertActive reads the status under the held write lock - live state, not the copy
// a caller read before the transaction opened.
//
// It prefers AccountStatusReader because this runs on the money path, once per leg,
// INSIDE the write transaction: reading a whole account row to look at one column
// costs a timestamp parse and an allocation per leg, and that showed up as a
// measurable write-throughput regression. GetAccount is the fallback for a Tx that
// offers no cheaper read.
func (g freezeGuardTx) assertActive(id AccountID) error {
	if r, ok := g.Tx.(AccountStatusReader); ok {
		status, err := r.AccountStatus(id)
		if err != nil {
			return err
		}
		if status.IsFrozen() {
			return ErrAccountFrozen
		}
		return nil
	}
	a, err := g.Tx.GetAccount(id)
	if err != nil {
		return err
	}
	if a.Frozen() {
		return ErrAccountFrozen
	}
	return nil
}

package core

import (
	"context"
	"errors"
	"time"
)

// Ledger is the entire domain surface api is allowed to touch (00-core.md §4a).
// api does auth and transport; everything financial happens behind this interface.
// All errors are typed (errors.go, R13). FROZEN contract.
type Ledger interface {
	// CreateAccount mints an account for an owner in a currency (R6, R9).
	CreateAccount(ctx context.Context, cmd CreateAccountCmd) (Account, error)

	// GetAccount returns the account record (R9); carries Currency and Owner so
	// api composes a {amount, currency} balance body. ErrAccountNotFound if unknown.
	GetAccount(ctx context.Context, id AccountID) (Account, error)

	// AccountsByOwner returns every account owned by a principal (R20, D-C1).
	AccountsByOwner(ctx context.Context, owner PrincipalID) ([]Account, error)

	// Balance returns the derived balance (sum of postings) for an account (R10).
	Balance(ctx context.Context, id AccountID) (Amount, error)

	// Transfer performs a balanced, authorised, idempotent transfer (R1-R8, R11).
	// Replaying an idempotency key returns the original result with no second
	// posting (R4).
	Transfer(ctx context.Context, cmd TransferCmd) (TransferResult, error)

	// Statement returns an account's postings in Seq order, paged (R12).
	Statement(ctx context.Context, id AccountID, page Page) (StatementPage, error)

	// ListCurrencies returns the public currency reference metadata (migration
	// 0002), ordered by code. Public reference data: not owned, not principal-scoped.
	ListCurrencies(ctx context.Context) ([]CurrencyMeta, error)

	// PlaceHold reserves Amount on Account without posting (an account hold). The
	// authorizer must own the account (R7, reused). It reduces the AVAILABLE balance
	// and is rejected if available (balance minus active holds) would go negative on a
	// non-AllowNegative account (ErrInsufficientFunds). Idempotent per (owner, key).
	PlaceHold(ctx context.Context, cmd HoldCmd) (Hold, error)

	// ReleaseHold releases an active hold, freeing the reserved funds. The authorizer
	// must own the held account (R7). An unknown or already-released hold returns
	// ErrHoldNotFound.
	ReleaseHold(ctx context.Context, authorizer PrincipalID, id HoldID) error

	// AvailableBalance is the posted balance minus the sum of active holds.
	AvailableBalance(ctx context.Context, id AccountID) (Amount, error)

	// Reverse posts a COMPENSATING entry that mirrors entryID's postings (R5). The
	// original entry is never mutated or deleted: it stays in the ledger and in the
	// statement, and the reversal is a new balanced entry (R1) that leaves total
	// conservation intact (R2).
	//
	// The compensating entry DEBITS the original's destination, so authorizer must
	// own that account (R7) and it must be able to fund the debit (R3). An entry
	// that already carries a reversal returns ErrAlreadyReversed (R13) rather than a
	// second compensating entry; an unknown entry returns ErrEntryNotFound.
	// Replaying idempotencyKey returns the original reversal (R4).
	Reverse(ctx context.Context, authorizer PrincipalID, entryID string, idempotencyKey string) (TransferResult, error)
}

// AccountFreezer is the freeze surface. It is a SEPARATE interface from Ledger, not
// two more methods on it, because Ledger is implemented by test fakes in other
// packages: widening it breaks every one of them in the same change, and a stream
// that cannot edit those files cannot land. A consumer that wants both takes
// FreezableLedger, which is what New returns, so this costs the caller nothing.
type AccountFreezer interface {
	// FreezeAccount puts an account into AccountFrozen: every money-moving operation
	// that names it on EITHER leg is refused with ErrAccountFrozen, while every read
	// path (GetAccount, Balance, Statement, AccountsByOwner, AvailableBalance) keeps
	// working - a frozen account must stay inspectable, or an operator cannot see why
	// it was frozen. Freezing an already-frozen account is a no-op SUCCESS, not an
	// error, so a retried freeze is safe. ErrAccountNotFound for an unknown account.
	//
	// There is no authorizer parameter. Freezing is an OPERATOR action, not the
	// owner's - an owner who could unfreeze their own account would make the control
	// worthless - and core has no concept of an operator principal. Who may call this
	// is the api layer's gate, exactly as it gates AllowNegative on CreateAccount.
	FreezeAccount(ctx context.Context, id AccountID) error

	// UnfreezeAccount returns an account to AccountActive. Unfreezing an active
	// account is a no-op success. Same ownership note as FreezeAccount.
	UnfreezeAccount(ctx context.Context, id AccountID) error
}

// FreezableLedger is the full engine surface: everything Ledger offers plus freeze.
// New returns it, so existing callers that hold the result as a Ledger are unchanged
// and a caller that needs freeze names this type instead of asserting for it.
type FreezableLedger interface {
	Ledger
	AccountFreezer
}

// ledger is the concrete invariant engine over a Store. It is the only writer of
// postings; all of R1-R8 are enforced here, in Transfer.
type ledger struct {
	store Store
	now   func() time.Time
}

// New constructs the engine. This is the only wiring point; main() passes the
// SQLite Store.
func New(store Store) FreezableLedger {
	// freezeGuard is applied HERE, at the one constructor, so no engine path can be
	// written that moves money past a freeze - including paths in files this one does
	// not know about. The explicit checks in Transfer and PlaceHold below are the
	// cheap caller-visible refusals; the guard is the invariant (see core/store.go).
	return &ledger{store: freezeGuard{store}, now: func() time.Time { return time.Now().UTC() }}
}

// CreateAccount is a thin single-INSERT path: the only invariant is that owner and
// currency are set (R6). core mints the opaque AccountID.
func (l *ledger) CreateAccount(ctx context.Context, cmd CreateAccountCmd) (Account, error) {
	if cmd.Owner == "" || cmd.Currency == "" {
		return Account{}, ErrInvalidAccount
	}
	a := Account{
		ID:            AccountID(newID("acct")),
		Owner:         cmd.Owner,
		Currency:      cmd.Currency,
		AllowNegative: cmd.AllowNegative,
		CreatedAt:     l.now(),
	}
	err := l.store.InTx(ctx, func(tx Tx) error {
		return tx.InsertAccount(a)
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

// GetAccount returns the account record or ErrAccountNotFound (R9).
func (l *ledger) GetAccount(ctx context.Context, id AccountID) (Account, error) {
	return l.store.GetAccount(ctx, id)
}

// AccountsByOwner returns the owner's accounts (R20, D-C1).
func (l *ledger) AccountsByOwner(ctx context.Context, owner PrincipalID) ([]Account, error) {
	return l.store.AccountsByOwner(ctx, owner)
}

// Balance returns the derived balance (R10); read-only, outside the write tx.
func (l *ledger) Balance(ctx context.Context, id AccountID) (Amount, error) {
	return l.store.Balance(ctx, id)
}

// Statement returns the account's postings keyset-paged on Seq (R12); read-only.
func (l *ledger) Statement(ctx context.Context, id AccountID, page Page) (StatementPage, error) {
	if page.Limit <= 0 {
		page.Limit = defaultPageLimit
	}
	if page.Limit > maxPageLimit {
		page.Limit = maxPageLimit
	}
	return l.store.Statement(ctx, id, page)
}

// ListCurrencies returns the currency reference metadata (0002); read-only, outside
// the write tx. The engine does no filtering or ordering - the adapter orders by code.
func (l *ledger) ListCurrencies(ctx context.Context) ([]CurrencyMeta, error) {
	return l.store.ListCurrencies(ctx)
}

// Transfer performs a balanced, authorised, idempotent transfer. The ordering
// matters (00-core.md §3): cheap caller-visible rejections (R1, R8, R7) happen
// before the transaction opens; fund sufficiency (R3) and the idempotency replay
// (R4) happen inside it, under the write lock, because they depend on live state.
func (l *ledger) Transfer(ctx context.Context, cmd TransferCmd) (TransferResult, error) {
	// --- pre-transaction: cheap, pure, no writes ---
	entries, err := buildEntries(cmd) // R1 + positive magnitude
	if err != nil {
		return TransferResult{}, err
	}

	from, err := l.store.GetAccount(ctx, cmd.From)
	if err != nil {
		return TransferResult{}, err // ErrAccountNotFound
	}
	to, err := l.store.GetAccount(ctx, cmd.To)
	if err != nil {
		return TransferResult{}, err
	}

	if from.Currency != to.Currency || from.Currency != cmd.Currency { // R8
		return TransferResult{}, ErrCurrencyMismatch
	}
	if from.Owner != cmd.Authorizer { // R7 - before any write
		return TransferResult{}, ErrUnauthorized
	}
	// Either leg frozen refuses the whole transfer: a freeze stops money arriving as
	// well as leaving, because a credit to a frozen account is money the ledger would
	// then be unable to move back out. Checked after R7 so authorisation still fails
	// first. The authoritative check is the one the freeze guard makes under the write
	// lock; this one is the early, typed refusal on accounts already in hand.
	if from.Frozen() || to.Frozen() {
		return TransferResult{}, ErrAccountFrozen
	}

	// --- transaction: serialized writer; R4 then R3 under the write lock (§5) ---
	var result TransferResult
	err = l.store.InTx(ctx, func(tx Tx) error {
		prior, ok, ferr := tx.FindTransferByKey(cmd.Authorizer, cmd.IdempotencyKey)
		if ferr != nil {
			return ferr
		}
		if ok { // R4: replay, no second post
			r, rerr := replayOutcome(prior, cmd)
			if rerr != nil {
				return rerr
			}
			result = r
			return nil
		}

		if !from.AllowNegative { // R3: live balance under the held write lock
			bal, berr := tx.Balance(cmd.From)
			if berr != nil {
				return berr
			}
			if bal+debitLeg(entries) < 0 {
				return ErrInsufficientFunds
			}
		}

		t := l.materialise(cmd, entries) // builds Transfer + its Postings (seq filled by adapter)
		if ierr := tx.InsertTransfer(t); ierr != nil {
			// C-3 replay backstop. The FindTransferByKey replay above is the normal
			// path and the write lock makes it atomic, so reaching here means the
			// constraint saw something the lookup did not. The storage layer that owns
			// the UNIQUE (owner, idempotency_key) constraint reads the row back and
			// hands it over, and a retry gets the ORIGINAL transfer instead of a 500.
			// Nothing is posted twice: the transfer INSERT is what failed, so no
			// posting row was reached.
			// The parameter check is replayOutcome's, not a second copy of it: a
			// key reused with DIFFERENT parameters is a conflict however the
			// collision was discovered. The backstop that skipped it returned a
			// success carrying a transfer the caller never asked for.
			var replayed *ReplayedTransferError
			if errors.As(ierr, &replayed) {
				r, rerr := replayOutcome(replayed.Existing, cmd)
				if rerr != nil {
					return rerr
				}
				result = r
				return nil
			}
			return ierr
		}
		result = TransferResult{Transfer: t, Replayed: false}
		return nil
	})
	if err != nil {
		return TransferResult{}, err
	}
	return result, nil
}

// replayOutcome is R4's ONE rule for a command whose idempotency key is already
// taken: an identical retry replays the original, and a key reused with different
// financial parameters is a conflict. Both discovery routes go through it - the
// fast-path FindTransferByKey lookup and the C-3 storage backstop - because the rule
// belongs to the key, not to the layer that happened to notice the collision.
func replayOutcome(prior Transfer, cmd TransferCmd) (TransferResult, error) {
	if !sameParams(prior, cmd) {
		return TransferResult{}, ErrIdempotencyConflict
	}
	return TransferResult{Transfer: prior, Replayed: true}, nil
}

// materialise builds the Transfer record and its balanced postings from a command
// and its validated entries. Posting.Seq is left zero: the storage adapter assigns
// it as MAX(seq)+1 per account inside the write transaction (D-B1).
func (l *ledger) materialise(cmd TransferCmd, entries []Entry) Transfer {
	now := l.now()
	tid := newID("xfer")
	postings := make([]Posting, 0, len(entries))
	for _, e := range entries {
		postings = append(postings, Posting{
			ID:         newID("post"),
			TransferID: tid,
			Account:    e.Account,
			Amount:     e.Amount,
			Currency:   cmd.Currency,
			CreatedAt:  now,
		})
	}
	return Transfer{
		ID:             tid,
		IdempotencyKey: cmd.IdempotencyKey,
		Owner:          cmd.Authorizer,
		From:           cmd.From,
		To:             cmd.To,
		Amount:         cmd.Amount,
		Currency:       cmd.Currency,
		CreatedAt:      now,
		Postings:       postings,
	}
}

// PlaceHold reserves funds without posting. The ordering mirrors Transfer: cheap,
// pure, caller-visible rejections (positive magnitude, currency, ownership) happen
// before the transaction opens; the idempotency replay and the available-funds check
// happen inside it, under the write lock, because they depend on live state.
func (l *ledger) PlaceHold(ctx context.Context, cmd HoldCmd) (Hold, error) {
	// --- pre-transaction: cheap, pure, no writes ---
	if cmd.Amount <= 0 { // a hold reserves a positive magnitude
		return Hold{}, ErrUnbalanced
	}
	acct, err := l.store.GetAccount(ctx, cmd.Account)
	if err != nil {
		return Hold{}, err // ErrAccountNotFound
	}
	if acct.Currency != cmd.Currency { // R8, reused
		return Hold{}, ErrCurrencyMismatch
	}
	if acct.Owner != cmd.Authorizer { // R7, reused - before any write
		return Hold{}, ErrUnauthorized
	}
	if acct.Frozen() { // a hold is the first half of moving money
		return Hold{}, ErrAccountFrozen
	}

	// --- transaction: serialized writer; replay then sufficiency under the lock ---
	var result Hold
	err = l.store.InTx(ctx, func(tx Tx) error {
		prior, ok, ferr := tx.FindHoldByKey(cmd.Authorizer, cmd.IdempotencyKey)
		if ferr != nil {
			return ferr
		}
		if ok { // replay: no second reservation
			if !sameHoldParams(prior, cmd) {
				return ErrIdempotencyConflict
			}
			result = prior
			return nil
		}

		if !acct.AllowNegative { // available (balance - active holds) must stay >= 0
			bal, berr := tx.Balance(cmd.Account)
			if berr != nil {
				return berr
			}
			held, herr := tx.ActiveHoldsTotal(cmd.Account)
			if herr != nil {
				return herr
			}
			if bal-held-cmd.Amount < 0 {
				return ErrInsufficientFunds
			}
		}

		h := Hold{
			ID:             HoldID(newID("hold")),
			Account:        cmd.Account,
			Owner:          cmd.Authorizer,
			Amount:         cmd.Amount,
			Currency:       cmd.Currency,
			IdempotencyKey: cmd.IdempotencyKey,
			Active:         true,
			CreatedAt:      l.now(),
		}
		if ierr := tx.InsertHold(h); ierr != nil {
			return ierr
		}
		result = h
		return nil
	})
	if err != nil {
		return Hold{}, err
	}
	return result, nil
}

// ReleaseHold frees an active hold's funds. The lookup, the ownership check and the
// release all happen under the write lock so a concurrent place/release cannot race.
func (l *ledger) ReleaseHold(ctx context.Context, authorizer PrincipalID, id HoldID) error {
	return l.store.InTx(ctx, func(tx Tx) error {
		h, ok, err := tx.GetHold(id)
		if err != nil {
			return err
		}
		if !ok || !h.Active { // unknown or already released
			return ErrHoldNotFound
		}
		if h.Owner != authorizer { // R7, reused: only the owner may release
			return ErrUnauthorized
		}
		return tx.ReleaseHold(id)
	})
}

// AvailableBalance is the posted balance minus the sum of active holds (read-only).
func (l *ledger) AvailableBalance(ctx context.Context, id AccountID) (Amount, error) {
	bal, err := l.store.Balance(ctx, id) // also the ErrAccountNotFound guard
	if err != nil {
		return 0, err
	}
	held, err := l.store.ActiveHoldsTotal(ctx, id)
	if err != nil {
		return 0, err
	}
	return bal - held, nil
}

// FreezeAccount and UnfreezeAccount are the two sides of one write, so they share
// setStatus. The read, the comparison and the write all happen inside the single
// write transaction: a concurrent freeze and unfreeze serialize rather than race,
// and a freeze is visible to every money-moving path the moment it commits.
func (l *ledger) FreezeAccount(ctx context.Context, id AccountID) error {
	return l.setStatus(ctx, id, AccountFrozen)
}

// UnfreezeAccount returns the account to AccountActive.
func (l *ledger) UnfreezeAccount(ctx context.Context, id AccountID) error {
	return l.setStatus(ctx, id, AccountActive)
}

// setStatus writes want unless the account already carries exactly it. The no-op
// case returns SUCCESS rather than an error: freezing an account that is already
// frozen has achieved what the caller asked for, and a retried operator action
// should not fail. It compares the NORMALISED stored status, so an unrecognised
// stored value is rewritten to a canonical one rather than left in place.
func (l *ledger) setStatus(ctx context.Context, id AccountID, want AccountStatus) error {
	return l.store.InTx(ctx, func(tx Tx) error {
		a, err := tx.GetAccount(id) // ErrAccountNotFound
		if err != nil {
			return err
		}
		// Already in the requested state: a no-op SUCCESS. The zero value is the
		// second spelling of AccountActive, so it counts as active here; anything
		// else that is not exactly `want` is REWRITTEN, which canonicalises a value
		// core does not recognise rather than leaving it in the row.
		if a.Status == want || (a.Status == "" && want == AccountActive) {
			return nil
		}
		w, ok := tx.(AccountStatusWriter)
		if !ok {
			// Storage cannot persist a status, so a freeze would be a lie. Refusing
			// is the only safe answer; silently succeeding would report an account as
			// frozen that every money path still treats as active.
			return ErrFreezeUnsupported
		}
		return w.SetAccountStatus(id, want)
	})
}

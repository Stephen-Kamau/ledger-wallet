// Package core is the double-entry ledger's invariant engine. It is the only
// package in the module that carries domain meaning, and it depends on nothing
// but the standard library: it defines the Store port (store.go) and talks to
// storage only through it, so the engine is unit-testable with a fake Store and
// the SQLite adapter is swappable. All enforcement (R1-R8) lives here.
package core

import "time"

// Amount is a signed quantity in the smallest unit of its currency (e.g. cents).
// A debit is negative, a credit is positive. Amounts only have meaning paired
// with a Currency; core never mixes currencies within a transfer (R8). Money is
// integer minor units throughout - no float ever touches a balance, because
// floating point is not associative and a ledger that is not associative is not
// conserved.
type Amount int64

// Currency is an ISO-ish label, opaque to core ("USD", "GBP"). It is a dumb
// scale label for the toy; core does no conversion (R8) and validates it only
// as non-empty.
type Currency string

// AccountID is an opaque id minted by core; it is never the owner.
type AccountID string

// PrincipalID is the owning principal, the auth subject (R6, R7).
type PrincipalID string

// Account is an owned balance holder. It stores NO balance field - the balance
// is derived from postings (R10). AllowNegative is the single, explicit escape
// hatch for the system/mint account (R3); every other account is floored at zero.
type Account struct {
	ID            AccountID
	Owner         PrincipalID
	Currency      Currency
	AllowNegative bool // true only for designated system/mint accounts
	// Status is the account's lifecycle state. The ZERO VALUE means active, so an
	// account row written before freeze existed - and any Account built by a caller
	// that predates this field - behaves exactly as it did. Use Frozen() rather than
	// comparing this field: enforcement must fail closed on a value core does not
	// recognise (see AccountStatus.IsFrozen).
	Status    AccountStatus
	CreatedAt time.Time
}

// Frozen reports whether this account refuses money-moving operations. It is the
// ONLY predicate enforcement should use.
func (a Account) Frozen() bool { return a.Status.IsFrozen() }

// CreateAccountCmd mints an account for an owner in a currency (R6, R9).
// AllowNegative is for system/mint provisioning only; the api layer gates who
// may set it (00-core.md open question 7).
type CreateAccountCmd struct {
	Owner         PrincipalID
	Currency      Currency
	AllowNegative bool
}

// AccountStatus is an account's lifecycle state. It is deliberately a string rather
// than a bool so a later state (closed, dormant) is an added constant, not a schema
// and contract change.
//
// The zero value ("") means AccountActive: freeze is an addition to an existing
// ledger, and every account that existed before it is active.
type AccountStatus string

const (
	// AccountActive is a normal account: every operation is permitted.
	AccountActive AccountStatus = "active"
	// AccountFrozen refuses every money-moving operation while leaving every read
	// path untouched - a frozen account must stay inspectable, or an operator cannot
	// see why it was frozen.
	AccountFrozen AccountStatus = "frozen"
)

// IsFrozen is the enforcement predicate, and it FAILS CLOSED: anything that is not
// the empty zero value and not AccountActive refuses money. A status core does not
// recognise - written by a newer build, or corrupted - must not be read as "fine to
// debit", so the unknown case refuses rather than permits.
func (s AccountStatus) IsFrozen() bool { return s != "" && s != AccountActive }

// Normalised maps the zero value onto AccountActive and anything core does not
// recognise onto AccountFrozen, so a WRITE always stores a canonical value. Reads
// keep the raw stored value on Account.Status so an operator can see what is there.
func (s AccountStatus) Normalised() AccountStatus {
	if s.IsFrozen() {
		return AccountFrozen
	}
	return AccountActive
}

// ErrAccountFrozen - a money-moving operation named a frozen account on either leg
// -> 409. It lives here rather than in errors.go because it is a property of the
// account, and because errors.go is outside this stream's claim; the sentinel shape
// is identical to every other typed domain error (R13), so api maps it with the same
// errors.Is row.
var ErrAccountFrozen = &LedgerError{Code: "account_frozen", Message: "account is frozen"}

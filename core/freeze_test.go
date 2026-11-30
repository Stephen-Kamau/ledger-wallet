package core

import (
	"context"
	"errors"
	"testing"
)

// This file carries the freeze properties that live at the UNIT level - the ones
// whose subject is a core invariant rather than an outside-visible outcome, and the
// ones tests/freeze_test.go cannot reach from the engine's public surface.
//
// What is deliberately NOT here: the either-leg transfer refusal, GetAccount and
// Balance staying readable, and unfreeze restoring normal operation. Stream B's
// tests/freeze_test.go proves all three end to end against the real adapter, which
// is a strictly stronger statement than a fake-backed copy of them would be.

// statusFakeStore is fakeStore plus the optional AccountStatusWriter capability.
// fakeStore deliberately does NOT implement it, which is itself a property under
// test below, so the capability is added by wrapping rather than by changing the
// shared fake.
type statusFakeStore struct{ *fakeStore }

func (f statusFakeStore) InTx(ctx context.Context, fn func(tx Tx) error) error {
	return f.fakeStore.InTx(ctx, func(tx Tx) error { return fn(statusFakeTx{Tx: tx, s: f.fakeStore}) })
}

type statusFakeTx struct {
	Tx
	s *fakeStore
}

func (t statusFakeTx) SetAccountStatus(id AccountID, status AccountStatus) error {
	a, ok := t.s.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}
	a.Status = status
	t.s.accounts[id] = a
	return nil
}

// freezeRig is a funded two-account ledger over the status-capable fake.
type freezeRig struct {
	l    FreezableLedger
	s    *fakeStore
	a, b Account
	ctx  context.Context
	keys int
}

func newFreezeRig(t *testing.T) *freezeRig {
	t.Helper()
	fs := newFakeStore()
	r := &freezeRig{l: New(statusFakeStore{fs}), s: fs, ctx: context.Background()}
	sys, err := r.l.CreateAccount(r.ctx, CreateAccountCmd{Owner: "sys", Currency: "USD", AllowNegative: true})
	if err != nil {
		t.Fatalf("create system account: %v", err)
	}
	if r.a, err = r.l.CreateAccount(r.ctx, CreateAccountCmd{Owner: "alice", Currency: "USD"}); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if r.b, err = r.l.CreateAccount(r.ctx, CreateAccountCmd{Owner: "alice", Currency: "USD"}); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if _, err = r.l.Transfer(r.ctx, TransferCmd{
		Authorizer: "sys", From: sys.ID, To: r.a.ID,
		Amount: 1000, Currency: "USD", IdempotencyKey: "mint",
	}); err != nil {
		t.Fatalf("fund a: %v", err)
	}
	return r
}

// key mints a fresh idempotency key so a refused call and its retry are never
// mistaken for an R4 replay of each other.
func (r *freezeRig) key(t *testing.T) string {
	t.Helper()
	r.keys++
	return t.Name() + "-" + string(rune('a'+r.keys))
}

func (r *freezeRig) transfer(t *testing.T, from, to AccountID) error {
	t.Helper()
	_, err := r.l.Transfer(r.ctx, TransferCmd{
		Authorizer: "alice", From: from, To: to,
		Amount: 10, Currency: "USD", IdempotencyKey: r.key(t),
	})
	return err
}

// TestFreeze_RefusesReversalTouchingAFrozenLeg is the test that binds the freeze
// chokepoint. core/reversal.go carries NO frozen check of its own: Reverse is
// refused only because core.New wraps the Store in freezeGuard, whose InsertTransfer
// checks every leg under the write lock. Delete that check and this test is the only
// thing in the repo that fails.
//
// The frozen account is the compensating entry's CREDIT leg - b owns and funds the
// debit side - so nothing in Reverse's own ownership or sufficiency path can catch
// it. Only a per-leg check can.
func TestFreeze_RefusesReversalTouchingAFrozenLeg(t *testing.T) {
	r := newFreezeRig(t)
	original, err := r.l.Transfer(r.ctx, TransferCmd{
		Authorizer: "alice", From: r.a.ID, To: r.b.ID,
		Amount: 100, Currency: "USD", IdempotencyKey: "to-be-reversed",
	})
	if err != nil {
		t.Fatalf("original transfer: %v", err)
	}
	postingsBefore := len(r.s.postings)

	if err := r.l.FreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	_, err = r.l.Reverse(r.ctx, "alice", original.Transfer.ID, "rev-key")
	if !errors.Is(err, ErrAccountFrozen) {
		t.Fatalf("reversal crediting a frozen account: got %v, want ErrAccountFrozen", err)
	}
	if len(r.s.postings) != postingsBefore {
		t.Fatalf("refused reversal posted %d legs", len(r.s.postings)-postingsBefore)
	}

	// The refusal is the freeze, not a broken reversal: unfreezing restores it.
	if err := r.l.UnfreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if _, err := r.l.Reverse(r.ctx, "alice", original.Transfer.ID, "rev-key"); err != nil {
		t.Fatalf("reversal after unfreeze: %v", err)
	}
}

// TestFreeze_RefusesPlaceHold - a hold is the first half of moving money, so a freeze
// that let one through could be worked around by reserving first and freezing after.
func TestFreeze_RefusesPlaceHold(t *testing.T) {
	r := newFreezeRig(t)
	if _, err := r.l.PlaceHold(r.ctx, HoldCmd{
		Account: r.a.ID, Authorizer: "alice", Amount: 5, Currency: "USD", IdempotencyKey: "hold-before",
	}); err != nil {
		t.Fatalf("baseline hold: %v", err)
	}
	if err := r.l.FreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	_, err := r.l.PlaceHold(r.ctx, HoldCmd{
		Account: r.a.ID, Authorizer: "alice", Amount: 5, Currency: "USD", IdempotencyKey: "hold-after",
	})
	if !errors.Is(err, ErrAccountFrozen) {
		t.Fatalf("hold on a frozen account: got %v, want ErrAccountFrozen", err)
	}
	if n := len(r.s.holds); n != 1 {
		t.Fatalf("refused hold reserved funds: %d holds, want 1", n)
	}
}

// TestFreeze_LeavesEveryReadPathWorking covers the reads tests/freeze_test.go does
// not reach. A frozen account must stay fully inspectable or an operator cannot see
// why it was frozen, and that is a property of EVERY read, not only the two an
// end-to-end test happens to call.
func TestFreeze_LeavesEveryReadPathWorking(t *testing.T) {
	r := newFreezeRig(t)
	if _, err := r.l.PlaceHold(r.ctx, HoldCmd{
		Account: r.a.ID, Authorizer: "alice", Amount: 40, Currency: "USD", IdempotencyKey: "held",
	}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	if err := r.l.FreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	available, err := r.l.AvailableBalance(r.ctx, r.a.ID)
	if err != nil {
		t.Fatalf("AvailableBalance on a frozen account: %v", err)
	}
	if available != 960 { // 1000 funded, 40 still reserved by the live hold
		t.Fatalf("AvailableBalance = %d, want 960", available)
	}
	page, err := r.l.Statement(r.ctx, r.a.ID, Page{})
	if err != nil {
		t.Fatalf("Statement on a frozen account: %v", err)
	}
	if len(page.Postings) != 1 {
		t.Fatalf("Statement returned %d postings, want the funding leg", len(page.Postings))
	}
	accounts, err := r.l.AccountsByOwner(r.ctx, "alice")
	if err != nil {
		t.Fatalf("AccountsByOwner with a frozen account: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("AccountsByOwner returned %d accounts, want 2", len(accounts))
	}
	var sawFrozen bool
	for _, acct := range accounts {
		if acct.ID == r.a.ID && acct.Frozen() {
			sawFrozen = true
		}
	}
	if !sawFrozen {
		t.Fatal("AccountsByOwner dropped the frozen account's status")
	}
}

// TestFreeze_IsIdempotentAndRejectsUnknownAccounts - a retried operator action must
// not fail because it already succeeded.
func TestFreeze_IsIdempotentAndRejectsUnknownAccounts(t *testing.T) {
	r := newFreezeRig(t)
	for i := 0; i < 2; i++ {
		if err := r.l.FreezeAccount(r.ctx, r.a.ID); err != nil {
			t.Fatalf("freeze %d: %v", i+1, err)
		}
	}
	if got := r.s.accounts[r.a.ID].Status; got != AccountFrozen {
		t.Fatalf("status after two freezes = %q, want frozen", got)
	}
	for i := 0; i < 2; i++ {
		if err := r.l.UnfreezeAccount(r.ctx, r.a.ID); err != nil {
			t.Fatalf("unfreeze %d: %v", i+1, err)
		}
	}
	if err := r.l.FreezeAccount(r.ctx, "acct_does_not_exist"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("freezing an unknown account: got %v, want ErrAccountNotFound", err)
	}
}

// TestFreeze_ZeroStatusIsActive - freeze is an addition to a ledger that already has
// accounts in it. Every row written before it existed carries the zero value, and
// must keep behaving exactly as it did.
func TestFreeze_ZeroStatusIsActive(t *testing.T) {
	r := newFreezeRig(t)
	if r.a.Status != "" {
		t.Fatalf("a newly created account carries %q, want the zero value", r.a.Status)
	}
	if r.a.Frozen() {
		t.Fatal("the zero status must read as active")
	}
	if err := r.transfer(t, r.a.ID, r.b.ID); err != nil {
		t.Fatalf("transfer on a zero-status account: %v", err)
	}
	// Unfreezing something already active is a no-op success, not a write.
	if err := r.l.UnfreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("unfreeze on a zero-status account: %v", err)
	}
	if got := r.s.accounts[r.a.ID].Status; got != "" {
		t.Fatalf("a no-op unfreeze rewrote the status to %q", got)
	}
}

// TestFreeze_UnrecognisedStatusFailsClosed - a status core does not know must refuse
// money, not permit it. The alternative reading (anything that is not exactly
// "frozen" is spendable) means a newer build's state, or a corrupted row, silently
// opens an account the ledger cannot reason about.
func TestFreeze_UnrecognisedStatusFailsClosed(t *testing.T) {
	r := newFreezeRig(t)
	acct := r.s.accounts[r.a.ID]
	acct.Status = AccountStatus("quarantined-by-a-newer-build")
	r.s.accounts[r.a.ID] = acct

	if err := r.transfer(t, r.a.ID, r.b.ID); !errors.Is(err, ErrAccountFrozen) {
		t.Fatalf("transfer from an unrecognised status: got %v, want ErrAccountFrozen", err)
	}
	if _, err := r.l.PlaceHold(r.ctx, HoldCmd{
		Account: r.a.ID, Authorizer: "alice", Amount: 5, Currency: "USD", IdempotencyKey: "unknown-status",
	}); !errors.Is(err, ErrAccountFrozen) {
		t.Fatalf("hold on an unrecognised status: got %v, want ErrAccountFrozen", err)
	}
	// Unfreeze repairs the row to a value core recognises.
	if err := r.l.UnfreezeAccount(r.ctx, r.a.ID); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if got := r.s.accounts[r.a.ID].Status; got != AccountActive {
		t.Fatalf("unfreeze left %q, want it canonicalised to active", got)
	}
}

// TestFreeze_StoreWithoutStatusCapabilityRefuses - storage that cannot persist a
// status must refuse rather than report a freeze that is not there. A silent success
// is the one failure mode that matters: an operator believing an account is locked
// down while every money path still treats it as active.
func TestFreeze_StoreWithoutStatusCapabilityRefuses(t *testing.T) {
	ctx := context.Background()
	l := New(newFakeStore()) // the shared fake implements no AccountStatusWriter
	a, err := l.CreateAccount(ctx, CreateAccountCmd{Owner: "alice", Currency: "USD"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := l.FreezeAccount(ctx, a.ID); !errors.Is(err, ErrFreezeUnsupported) {
		t.Fatalf("freeze without the capability: got %v, want ErrFreezeUnsupported", err)
	}
	got, err := l.GetAccount(ctx, a.ID)
	if err != nil || got.Frozen() {
		t.Fatalf("a refused freeze must leave the account active: %+v %v", got, err)
	}
}

// --- the C-3 replay backstop's complement ----------------------------------------

// replayBackstopStore forces the C-3 backstop open on every Transfer: the fast-path
// lookup always misses, and InsertTransfer always reports the key as already taken
// by `existing`. That is the disagreement between the engine's replay lookup and the
// storage constraint that the write lock makes unreachable from the public surface,
// so it is the only way to drive the backstop branch from core.
//
// internal/sqlite's TestAdapter_InsertTransferReplaysOnIdempotencyViolation binds
// that the backstop FIRES. This rig binds the other half - that it fires only when
// the parameters actually match - which a test of the firing case cannot reach, and
// which mutating the firing case away would not have revealed.
type replayBackstopStore struct {
	Store
	existing Transfer
}

func (s replayBackstopStore) InTx(ctx context.Context, fn func(tx Tx) error) error {
	return s.Store.InTx(ctx, func(tx Tx) error {
		return fn(replayBackstopTx{Tx: tx, existing: s.existing})
	})
}

type replayBackstopTx struct {
	Tx
	existing Transfer
}

func (t replayBackstopTx) FindTransferByKey(PrincipalID, string) (Transfer, bool, error) {
	return Transfer{}, false, nil
}

func (t replayBackstopTx) InsertTransfer(Transfer) error {
	return &ReplayedTransferError{Existing: t.existing}
}

// TestReplayBackstop_AppliesTheSameParameterRule_AsTheFastPath - R4 has one rule, so
// both replay paths must apply it. A key reused with different financial parameters
// is a conflict (409); only an identical retry is a replay (200 carrying the
// original). A backstop that skipped the parameter check would hand a caller a
// SUCCESS carrying a transfer they did not ask for.
func TestReplayBackstop_AppliesTheSameParameterRule_AsTheFastPath(t *testing.T) {
	r := newFreezeRig(t)
	original, err := r.l.Transfer(r.ctx, TransferCmd{
		Authorizer: "alice", From: r.a.ID, To: r.b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "backstop-key",
	})
	if err != nil {
		t.Fatalf("the original transfer: %v", err)
	}
	c, err := r.l.CreateAccount(r.ctx, CreateAccountCmd{Owner: "alice", Currency: "USD"})
	if err != nil {
		t.Fatalf("create the third account: %v", err)
	}
	backstop := New(replayBackstopStore{Store: statusFakeStore{r.s}, existing: original.Transfer})

	// Identical parameters: still a replay of the original, unchanged behaviour.
	same, err := backstop.Transfer(r.ctx, TransferCmd{
		Authorizer: "alice", From: r.a.ID, To: r.b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "backstop-key",
	})
	if err != nil || !same.Replayed || same.Transfer.ID != original.Transfer.ID {
		t.Fatalf("an identical retry must replay the original: %+v %v", same, err)
	}

	// Each differing parameter is a conflict, not a success carrying someone else's
	// transfer.
	for _, tc := range []struct {
		name string
		cmd  TransferCmd
	}{
		{"amount", TransferCmd{Authorizer: "alice", From: r.a.ID, To: r.b.ID, Amount: 99, Currency: "USD", IdempotencyKey: "backstop-key"}},
		{"destination", TransferCmd{Authorizer: "alice", From: r.a.ID, To: c.ID, Amount: 10, Currency: "USD", IdempotencyKey: "backstop-key"}},
		{"source", TransferCmd{Authorizer: "alice", From: r.b.ID, To: r.a.ID, Amount: 10, Currency: "USD", IdempotencyKey: "backstop-key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := backstop.Transfer(r.ctx, tc.cmd)
			if !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("a key reused with a different %s returned %+v %v, want ErrIdempotencyConflict", tc.name, got, err)
			}
		})
	}
}

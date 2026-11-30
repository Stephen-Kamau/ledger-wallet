package tests

// This file proves the property `freeze-v4` exists for: an account can be frozen and
// unfrozen, a frozen account refuses every money-moving operation while still being
// readable, and a freeze racing a transfer never leaves the ledger unbalanced. Per
// AIGILE_PLAN/current/round_0/plan.md Stream B, enforcement must live in core (not the
// api layer alone), because a direct core caller would otherwise bypass it the same way
// `build-v1`'s C-1 finding did for a different rule.
//
// CONTRACT, reconciled against Amara's landed core (verified in the coordinator's
// integrated tree, not yet in this clone -- see the commit message for how this file
// was updated once the real shapes were known):
//
//	type AccountFreezer interface {
//	    FreezeAccount(ctx context.Context, id AccountID) error
//	    UnfreezeAccount(ctx context.Context, id AccountID) error
//	}
//	type FreezableLedger interface { Ledger; AccountFreezer }
//	func New(store Store) FreezableLedger
//
// No authorizer parameter: freezing is an operator action, not the account owner's (an
// owner who could unfreeze their own account would make the control worthless), and core
// has no operator principal -- the api layer gates who may call it, the same way it gates
// AllowNegative on CreateAccount. Both methods return error alone, not (Account, error);
// a caller that wants the post-freeze state re-reads via GetAccount.
//
// Enforcement is a freezeGuard wrapping Store inside core.New, so the refusal is raised
// at InsertTransfer/InsertHold under the write lock rather than only in Transfer's
// pre-check -- the race test below asserts the outside-visible property (every call
// either fully posts or posts nothing, tagged ErrAccountFrozen) rather than assuming
// which internal call site raises it.
//
// This clone does not compile until Stream A's core package actually lands here; the
// contract above is taken on the coordinator's word, read from her integrated tree.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Stephen-Kamau/ledger-wallet/core"
)

// asFreezable recovers the FreezeAccount/UnfreezeAccount surface from the core.Ledger
// newLedger (tests/harness_test.go, not in this stream's scope) hands back. core.New
// returns core.FreezableLedger; narrowing it to core.Ledger in the shared harness is a
// static choice the harness file is free to make, so the concrete value underneath still
// satisfies FreezableLedger and the assertion here cannot fail unless core.New stops
// returning one.
func asFreezable(t *testing.T, l core.Ledger) core.FreezableLedger {
	t.Helper()
	fl, ok := l.(core.FreezableLedger)
	if !ok {
		t.Fatalf("ledger %T does not implement core.FreezableLedger", l)
	}
	return fl
}

func freezeAcct(t *testing.T, l core.Ledger, id core.AccountID) {
	t.Helper()
	if err := asFreezable(t, l).FreezeAccount(context.Background(), id); err != nil {
		t.Fatalf("FreezeAccount(%s): %v", id, err)
	}
}

func unfreezeAcct(t *testing.T, l core.Ledger, id core.AccountID) {
	t.Helper()
	if err := asFreezable(t, l).UnfreezeAccount(context.Background(), id); err != nil {
		t.Fatalf("UnfreezeAccount(%s): %v", id, err)
	}
}

// TestFreeze_RacingTransferLeavesLedgerBalanced races FreezeAccount against N concurrent
// transfers debiting the same account, released together. Whatever the interleaving --
// some transfers land before the freeze commits, the rest are refused by it -- the
// property is: every transfer either fully posted its balanced pair of legs or posted
// nothing at all (ErrAccountFrozen), and the ledger-wide invariants (conservation, no
// negative normal balance, seq integrity, referential integrity) hold afterward. This is
// the test an enforcement point ABOVE core's single write transaction (e.g. a check in
// api only) could not pass: a direct core caller would race straight past it. It does not
// assume the refusal is raised from Transfer's pre-check specifically -- freezeGuard may
// raise it at InsertTransfer instead; either way the caller sees ErrAccountFrozen and
// nothing is posted.
func TestFreeze_RacingTransferLeavesLedgerBalanced(t *testing.T) {
	l, db := newLedger(t)
	ctx := context.Background()
	sys := newSystemAccount(t, l)
	acct := newAccount(t, l, "alice")
	dst := newAccount(t, l, "bob")

	const N = 64
	fund(t, l, sys, acct, N) // every transfer, if it lands, is affordable

	// N transfer goroutines plus one freezer, released together so the freeze genuinely
	// races the transfers rather than running strictly before or after them.
	ready, start := barrier(N + 1)
	results := make([]error, N)
	var wg sync.WaitGroup
	wg.Add(N + 1)
	for i := 0; i < N; i++ {
		go func(i int) {
			defer wg.Done()
			ready.Done()
			<-start
			results[i], _ = transferRetry(ctx, l, core.TransferCmd{
				Authorizer: "alice", From: acct, To: dst,
				Amount: 1, Currency: usd,
				IdempotencyKey: fmt.Sprintf("freeze-race-%d", i),
			})
		}(i)
	}
	go func() {
		defer wg.Done()
		ready.Done()
		<-start
		freezeAcct(t, l, acct)
	}()
	ready.Wait()
	close(start)
	wg.Wait()

	succeeded, refused := 0, 0
	for i, err := range results {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, core.ErrAccountFrozen):
			refused++
		default:
			t.Fatalf("transfer %d: unexpected error: %v", i, err)
		}
	}
	if succeeded+refused != N {
		t.Fatalf("race: %d succeeded + %d refused != N=%d", succeeded, refused, N)
	}
	t.Logf("freeze race: succeeded=%d refused=%d", succeeded, refused)

	// The ledger-wide invariants must hold regardless of how the race resolved: no
	// partial posting, no lost or doubled leg, no negative balance.
	if failed := assertInvariants(t, db, l, sys, acct, dst); failed != 0 {
		t.Fatalf("freeze race: %d invariant failures", failed)
	}

	// The freeze itself must have committed by the time every goroutine has returned.
	got, err := l.GetAccount(ctx, acct)
	if err != nil {
		t.Fatalf("GetAccount after race: %v", err)
	}
	if !got.Frozen() {
		t.Fatalf("freeze race: account status = %v, want frozen", got.Status)
	}

	// dst received exactly one credit per transfer that actually posted -- proves the
	// race did not let a refused transfer's legs through, and did not lose a landed one.
	if gotBal := balance(t, l, dst); int64(gotBal) != int64(succeeded) {
		t.Fatalf("freeze race: dst balance %d != succeeded %d", gotBal, succeeded)
	}
	// src: started at N, debited once per succeeded transfer.
	if gotBal := balance(t, l, acct); int64(gotBal) != int64(N-succeeded) {
		t.Fatalf("freeze race: src balance %d != N-succeeded=%d", gotBal, N-succeeded)
	}
}

// TestFreeze_RefusesEitherLegWhileReadable proves a frozen account refuses a transfer
// whether it is the debited (From) or credited (To) leg, that reads (GetAccount,
// Balance) remain unaffected, and that UnfreezeAccount restores normal operation.
func TestFreeze_RefusesEitherLegWhileReadable(t *testing.T) {
	l, _ := newLedger(t)
	ctx := context.Background()
	sys := newSystemAccount(t, l)
	frozen := newAccount(t, l, "alice")
	other := newAccount(t, l, "bob")
	fund(t, l, sys, frozen, 10)
	fund(t, l, sys, other, 10)

	freezeAcct(t, l, frozen)

	// Readable while frozen (R9/R10 unaffected by freeze).
	acct, err := l.GetAccount(ctx, frozen)
	if err != nil {
		t.Fatalf("GetAccount(frozen): %v", err)
	}
	if !acct.Frozen() {
		t.Fatalf("GetAccount(frozen).Status = %v, want frozen", acct.Status)
	}
	if got := balance(t, l, frozen); got != 10 {
		t.Fatalf("Balance(frozen) = %d, want 10 (reads unaffected)", got)
	}

	// Refused as the debited leg.
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: frozen, To: other,
		Amount: 1, Currency: usd, IdempotencyKey: "from-frozen",
	}); !errors.Is(err, core.ErrAccountFrozen) {
		t.Fatalf("transfer FROM frozen account: got %v, want ErrAccountFrozen", err)
	}

	// Refused as the credited leg too -- a frozen account cannot receive funds either,
	// or money could still move INTO an account the freeze was meant to lock down.
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "bob", From: other, To: frozen,
		Amount: 1, Currency: usd, IdempotencyKey: "to-frozen",
	}); !errors.Is(err, core.ErrAccountFrozen) {
		t.Fatalf("transfer TO frozen account: got %v, want ErrAccountFrozen", err)
	}

	// Neither refused attempt moved anything.
	if got := balance(t, l, frozen); got != 10 {
		t.Fatalf("Balance(frozen) after refusals = %d, want 10 unchanged", got)
	}
	if got := balance(t, l, other); got != 10 {
		t.Fatalf("Balance(other) after refusals = %d, want 10 unchanged", got)
	}

	// Unfreeze restores normal operation on both legs.
	unfreezeAcct(t, l, frozen)
	acct, err = l.GetAccount(ctx, frozen)
	if err != nil {
		t.Fatalf("GetAccount after unfreeze: %v", err)
	}
	if acct.Frozen() {
		t.Fatalf("GetAccount after unfreeze: Status = %v, want active", acct.Status)
	}
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: frozen, To: other,
		Amount: 1, Currency: usd, IdempotencyKey: "after-unfreeze",
	}); err != nil {
		t.Fatalf("transfer after unfreeze: unexpected error: %v", err)
	}
	if got := balance(t, l, frozen); got != 9 {
		t.Fatalf("Balance(frozen) after unfreeze+transfer = %d, want 9", got)
	}
}

package tests

// This file proves the plain (non-raced) half of R4: posting the same transfer twice,
// sequentially, with the same idempotency key returns the FIRST transfer and posts
// nothing a second time. tests/concurrency_test.go's TestR4_ConcurrentReplaySameKey
// already proves the same property under 32-goroutine contention, exercising the UNIQUE
// (owner, idempotency_key) backstop path; this file exercises the ordinary fast-path
// lookup (core.ledger.Transfer's FindTransferByKey check inside the write transaction,
// before any insert is attempted) that a sequential retry -- a client simply resubmitting
// after a dropped response -- takes every time. Both levels matter: the backstop is
// deliberately not this file's job to prove.
//
// This file does not touch core.AccountStatus/ErrAccountFrozen and compiles today,
// independent of Stream A's freeze work landing.

import (
	"context"
	"errors"
	"testing"

	"github.com/Stephen-Kamau/ledger-wallet/core"
)

// TestReplay_SameKeyReturnsFirstTransferNoDoublePost posts a transfer, then replays the
// exact same command (same idempotency key, same financial parameters). The property:
// the second call returns Replayed=true naming the SAME transfer id as the first, exactly
// one transfer row and one balanced pair of postings exist for the key, and the balance
// moved exactly once.
func TestReplay_SameKeyReturnsFirstTransferNoDoublePost(t *testing.T) {
	l, db := newLedger(t)
	ctx := context.Background()
	sys := newSystemAccount(t, l)
	a := newAccount(t, l, "alice")
	b := newAccount(t, l, "bob")
	fund(t, l, sys, a, 10)

	const key = "replay-key"
	cmd := core.TransferCmd{
		Authorizer: "alice", From: a, To: b,
		Amount: 3, Currency: usd, IdempotencyKey: key,
	}

	first, err := l.Transfer(ctx, cmd)
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	if first.Replayed {
		t.Fatalf("first transfer: Replayed = true, want false (this is the original write)")
	}
	if first.Transfer.ID == "" {
		t.Fatal("first transfer: empty transfer ID")
	}

	second, err := l.Transfer(ctx, cmd)
	if err != nil {
		t.Fatalf("second (replayed) transfer: %v", err)
	}
	if !second.Replayed {
		t.Fatal("second transfer: Replayed = false, want true (duplicate key, same params)")
	}
	if second.Transfer.ID != first.Transfer.ID {
		t.Fatalf("replay returned a different transfer: first=%s second=%s", first.Transfer.ID, second.Transfer.ID)
	}

	// A third call for good measure: still the same transfer, still no new write.
	third, err := l.Transfer(ctx, cmd)
	if err != nil {
		t.Fatalf("third (replayed) transfer: %v", err)
	}
	if !third.Replayed || third.Transfer.ID != first.Transfer.ID {
		t.Fatalf("third transfer: want replay of %s, got Replayed=%v ID=%s", first.Transfer.ID, third.Replayed, third.Transfer.ID)
	}

	// Exactly one transfer row for the key, regardless of three Transfer() calls.
	if n := scalar(t, db, `SELECT COUNT(*) FROM transfers WHERE owner=? AND idempotency_key=?`, "alice", key); n != 1 {
		t.Fatalf("replay: want 1 transfer row for key, got %d", n)
	}
	// Exactly one debit + one credit posted -- not three pairs.
	if n := scalar(t, db, `
		SELECT COUNT(*) FROM postings WHERE transfer_id IN
		(SELECT id FROM transfers WHERE owner=? AND idempotency_key=?)`, "alice", key); n != 2 {
		t.Fatalf("replay: want 2 postings for the key, got %d", n)
	}

	// Balance moved exactly once: 10 -> 7, not 10 -> 1 (three debits).
	if got := balance(t, l, a); got != 7 {
		t.Fatalf("replay: want balance moved exactly once (7), got %d", got)
	}
	if got := balance(t, l, b); got != 3 {
		t.Fatalf("replay: want b=3, got %d", got)
	}
	if failed := assertInvariants(t, db, l, sys, a, b); failed != 0 {
		t.Fatalf("replay: %d invariant failures", failed)
	}
}

// TestReplay_SameKeyDifferentParamsConflicts proves the complement: a key reused with
// DIFFERENT financial parameters is not treated as a replay of the original -- it is a
// distinct, refused request (R4's sameParams check), so a client cannot silently redirect
// an already-posted transfer's money by resubmitting its key with a different amount or
// destination.
func TestReplay_SameKeyDifferentParamsConflicts(t *testing.T) {
	l, db := newLedger(t)
	ctx := context.Background()
	sys := newSystemAccount(t, l)
	a := newAccount(t, l, "alice")
	b := newAccount(t, l, "bob")
	c := newAccount(t, l, "carol")
	fund(t, l, sys, a, 10)

	const key = "replay-conflict-key"
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a, To: b,
		Amount: 3, Currency: usd, IdempotencyKey: key,
	}); err != nil {
		t.Fatalf("original transfer: %v", err)
	}

	// Same key, different destination: must be refused, not replayed and not posted.
	_, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a, To: c,
		Amount: 3, Currency: usd, IdempotencyKey: key,
	})
	if !errors.Is(err, core.ErrIdempotencyConflict) {
		t.Fatalf("conflicting replay: got %v, want ErrIdempotencyConflict", err)
	}

	// Still exactly one transfer for the key, and only the original's postings exist.
	if n := scalar(t, db, `SELECT COUNT(*) FROM transfers WHERE owner=? AND idempotency_key=?`, "alice", key); n != 1 {
		t.Fatalf("conflict: want 1 transfer row for key, got %d", n)
	}
	if got := balance(t, l, a); got != 7 {
		t.Fatalf("conflict: want balance moved exactly once (7), got %d", got)
	}
	if got := balance(t, l, c); got != 0 {
		t.Fatalf("conflict: carol must never have been credited, got %d", got)
	}
	if failed := assertInvariants(t, db, l, sys, a, b, c); failed != 0 {
		t.Fatalf("conflict: %d invariant failures", failed)
	}
}

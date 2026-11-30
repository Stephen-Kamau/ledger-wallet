package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Stephen-Kamau/ledger-wallet/core"
	"github.com/Stephen-Kamau/ledger-wallet/internal/sqlite"
)

// This file carries the two adapter-level properties no test above it can reach.
//
// The C-3 replay backstop is the first. Both tests/replay_test.go and the
// pre-existing TestR4_ConcurrentReplaySameKey drive the engine's public surface,
// where FindTransferByKey's fast-path lookup always wins under the write lock, so
// the UNIQUE violation never fires and the backstop is never executed. Only a direct
// Tx.InsertTransfer call reaches it.
//
// The second is the adapter's behaviour on a schema that predates migration 0005.
// The adapter DETECTS accounts.status and never creates it - an ALTER issued from
// the adapter makes an adapter-touched database diverge from a freshly migrated one,
// which tests/migrations_test.go TestR16_BootstrapParity catches - so "no column
// yet" is a real state it has to handle, and this package's embeddedSchema is where
// that state actually exists.

// addStatusColumn is migration 0005's statement, repeated here because this
// package's tests run on sqlite.Open's embeddedSchema, which carries no migrations.
// It is the migration's exact DDL, CHECK included, so a non-canonical status written
// by the adapter fails here the same way it would in a migrated database.
const addStatusColumn = `ALTER TABLE accounts ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
                         CHECK (status IN ('active', 'frozen'))`

func freezeLedger(t *testing.T) (core.FreezableLedger, *sqlite.Store) {
	return openFreezeStore(t, true)
}

// openFreezeStore opens a standalone adapter database, optionally evolved to the
// post-0005 schema.
func openFreezeStore(t *testing.T, migrated bool) (core.FreezableLedger, *sqlite.Store) {
	t.Helper()
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "freeze.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if migrated {
		if _, err := store.DB().ExecContext(ctx, addStatusColumn); err != nil {
			t.Fatalf("apply the 0005 column: %v", err)
		}
	}
	return core.New(store), store
}

func freezeAccount(t *testing.T, l core.FreezableLedger, owner string, allowNegative bool) core.Account {
	t.Helper()
	a, err := l.CreateAccount(context.Background(), core.CreateAccountCmd{
		Owner: core.PrincipalID(owner), Currency: "USD", AllowNegative: allowNegative,
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	return a
}

// TestAdapter_FreezePersistsAndIsEnforcedAgainstRealStorage proves the status
// survives the round trip through SQL - written by SetAccountStatus, read back by
// both account read paths - and that the refusal holds against the real adapter
// rather than a fake. The CHECK constraint in addStatusColumn makes this also a test
// that the adapter only ever writes a value the schema accepts.
func TestAdapter_FreezePersistsAndIsEnforcedAgainstRealStorage(t *testing.T) {
	ctx := context.Background()
	l, store := freezeLedger(t)
	sys := freezeAccount(t, l, "sys", true)
	a := freezeAccount(t, l, "alice", false)
	b := freezeAccount(t, l, "alice", false)
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 500, Currency: "USD", IdempotencyKey: "fund",
	}); err != nil {
		t.Fatalf("fund: %v", err)
	}

	if err := l.FreezeAccount(ctx, a.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	var stored string
	if err := store.DB().QueryRowContext(ctx,
		`SELECT status FROM accounts WHERE id = ?`, string(a.ID)).Scan(&stored); err != nil {
		t.Fatalf("read the column back: %v", err)
	}
	if stored != "frozen" {
		t.Fatalf("column holds %q, want frozen", stored)
	}

	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a.ID, To: b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "while-frozen",
	}); !errors.Is(err, core.ErrAccountFrozen) {
		t.Fatalf("transfer while frozen: want ErrAccountFrozen, got %v", err)
	}
	var postings int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE account_id = ?`, string(a.ID)).Scan(&postings); err != nil {
		t.Fatalf("count postings: %v", err)
	}
	if postings != 1 { // the funding credit, nothing else
		t.Fatalf("the refused transfer wrote %d extra postings", postings-1)
	}

	if err := l.UnfreezeAccount(ctx, a.ID); err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a.ID, To: b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "after-unfreeze",
	}); err != nil {
		t.Fatalf("transfer after unfreeze: %v", err)
	}
}

// TestAdapter_WithoutStatusColumnRefusesFreezeAndReadsAsActive - on a schema that
// predates 0005 every other path must behave exactly as it did before freeze
// existed, and freeze itself must refuse rather than report a lock-down it cannot
// persist.
func TestAdapter_WithoutStatusColumnRefusesFreezeAndReadsAsActive(t *testing.T) {
	ctx := context.Background()
	l, _ := openFreezeStore(t, false)
	sys := freezeAccount(t, l, "sys", true)
	a := freezeAccount(t, l, "alice", false)
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 100, Currency: "USD", IdempotencyKey: "fund",
	}); err != nil {
		t.Fatalf("transfer on a pre-0005 schema: %v", err)
	}
	if err := l.FreezeAccount(ctx, a.ID); !errors.Is(err, core.ErrFreezeUnsupported) {
		t.Fatalf("freeze without the column: want ErrFreezeUnsupported, got %v", err)
	}
	got, err := l.GetAccount(ctx, a.ID)
	if err != nil || got.Frozen() {
		t.Fatalf("a pre-0005 account must read as active: %+v %v", got, err)
	}
	accounts, err := l.AccountsByOwner(ctx, "alice")
	if err != nil || len(accounts) != 1 {
		t.Fatalf("AccountsByOwner on a pre-0005 schema: %v %v", accounts, err)
	}
	if bal, err := l.Balance(ctx, a.ID); err != nil || bal != 100 {
		t.Fatalf("Balance on a pre-0005 schema: %d %v", bal, err)
	}
}

// TestAdapter_InsertTransferReplaysOnIdempotencyViolation is the C-3 backstop, and
// the only test in the repo that executes it. It drives Tx.InsertTransfer directly
// with a DIFFERENT transfer carrying an idempotency key that is already taken -
// the disagreement between the engine's replay lookup and the constraint that no
// engine-level call can produce, because BEGIN IMMEDIATE makes the two atomic.
//
// The property: the violation becomes the transfer that already exists, nothing is
// posted twice, and the duplicate row does not land.
func TestAdapter_InsertTransferReplaysOnIdempotencyViolation(t *testing.T) {
	ctx := context.Background()
	l, store := freezeLedger(t)
	sys := freezeAccount(t, l, "sys", true)
	a := freezeAccount(t, l, "alice", false)
	first, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 100, Currency: "USD", IdempotencyKey: "taken",
	})
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}

	countPostings := func() int {
		t.Helper()
		var n int
		if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM postings`).Scan(&n); err != nil {
			t.Fatalf("count postings: %v", err)
		}
		return n
	}
	before := countPostings()

	var insertErr error
	now := time.Now().UTC()
	if err := store.InTx(ctx, func(tx core.Tx) error {
		insertErr = tx.InsertTransfer(core.Transfer{
			ID: "xfer_duplicate", IdempotencyKey: "taken", Owner: "sys",
			From: sys.ID, To: a.ID, Amount: 100, Currency: "USD", CreatedAt: now,
			Postings: []core.Posting{
				{ID: "post_dup_debit", TransferID: "xfer_duplicate", Account: sys.ID, Amount: -100, Currency: "USD", CreatedAt: now},
				{ID: "post_dup_credit", TransferID: "xfer_duplicate", Account: a.ID, Amount: 100, Currency: "USD", CreatedAt: now},
			},
		})
		// Commit deliberately: the claim is that the refused insert left nothing
		// behind, which a rollback would mask.
		return nil
	}); err != nil {
		t.Fatalf("InTx: %v", err)
	}

	var replay *core.ReplayedTransferError
	if !errors.As(insertErr, &replay) {
		t.Fatalf("duplicate idempotency key: got %v, want a ReplayedTransferError", insertErr)
	}
	if replay.Existing.ID != first.Transfer.ID {
		t.Fatalf("replay carried transfer %q, want the original %q", replay.Existing.ID, first.Transfer.ID)
	}
	if len(replay.Existing.Postings) != 2 {
		t.Fatalf("replay carried %d postings, want the original's two legs", len(replay.Existing.Postings))
	}
	// A caller that does not unwrap it still gets 409, not an unmapped 500.
	if !errors.Is(insertErr, core.ErrIdempotencyConflict) {
		t.Fatal("an unhandled replay must read as ErrIdempotencyConflict")
	}
	if after := countPostings(); after != before {
		t.Fatalf("nothing may be posted twice: %d postings became %d", before, after)
	}
	var duplicates int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM transfers WHERE id = 'xfer_duplicate'`).Scan(&duplicates); err != nil {
		t.Fatalf("count duplicates: %v", err)
	}
	if duplicates != 0 {
		t.Fatal("the duplicate transfer row landed")
	}

	// And the engine's own replay still works on top of the backstop.
	again, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 100, Currency: "USD", IdempotencyKey: "taken",
	})
	if err != nil || !again.Replayed || again.Transfer.ID != first.Transfer.ID {
		t.Fatalf("engine replay after the backstop fired: %+v %v", again, err)
	}
}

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

// TestAdapter_StaleLegacyAnswerDoesNotSurviveTheMigration is the complement of
// TestAdapter_WithoutStatusColumnRefusesFreezeAndReadsAsActive. That test binds what
// a pre-0005 schema does; this one binds that the pre-0005 answer is not KEPT once
// the schema stops being pre-0005.
//
// The route in is a process that served traffic against a pre-0005 database while
// another applied migration 0005: the first handle has already answered "no status
// column" for every read, and if that answer is remembered it keeps selecting the
// legacy reader, whose literal empty-string status core defines as active. A frozen
// account would then be debited by the one process that had been running longest.
func TestAdapter_StaleLegacyAnswerDoesNotSurviveTheMigration(t *testing.T) {
	ctx := context.Background()
	l, store := openFreezeStore(t, false) // pre-0005
	sys := freezeAccount(t, l, "sys", true)
	a := freezeAccount(t, l, "alice", false)
	// Every call so far has asked this handle the schema question and been told
	// "no status column", which was true at the time.
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 500, Currency: "USD", IdempotencyKey: "fund",
	}); err != nil {
		t.Fatalf("fund on the pre-0005 schema: %v", err)
	}

	// Another process migrates and freezes. This handle is not told.
	if _, err := store.DB().ExecContext(ctx, addStatusColumn); err != nil {
		t.Fatalf("apply the 0005 column: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE accounts SET status = 'frozen' WHERE id = ?`, string(a.ID)); err != nil {
		t.Fatalf("freeze from outside this handle: %v", err)
	}

	b := freezeAccount(t, l, "alice", false)
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a.ID, To: b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "after-migration",
	}); !errors.Is(err, core.ErrAccountFrozen) {
		t.Fatalf("a frozen account was debited through a handle that had cached the pre-0005 answer: want ErrAccountFrozen, got %v", err)
	}
	var postings int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE account_id = ?`, string(a.ID)).Scan(&postings); err != nil {
		t.Fatalf("count postings: %v", err)
	}
	if postings != 1 { // the funding credit, nothing else
		t.Fatalf("the refused transfer wrote %d extra postings", postings-1)
	}

	// The read paths and the freeze capability are no longer stuck in the legacy
	// shape either.
	got, err := l.GetAccount(ctx, a.ID)
	if err != nil || !got.Frozen() {
		t.Fatalf("GetAccount after the migration: %+v %v, want the account to read as frozen", got, err)
	}
	if err := l.FreezeAccount(ctx, b.ID); err != nil {
		t.Fatalf("FreezeAccount after the migration: %v, want it to work now the column exists", err)
	}
}

// shadowPragmaTableInfo makes the adapter's schema probe fail on an otherwise
// healthy connection. A real table of that name shadows the table-valued function
// the probe calls, so the probe query errors with "'pragma_table_info' is not a
// function" while every ordinary query on the database still works - which is the
// shape of a transient probe failure, isolated to the one statement under test.
const shadowPragmaTableInfo = `CREATE TABLE pragma_table_info (unused TEXT)`

// TestAdapter_UnreadableSchemaRefusesRatherThanAssumingLegacy is the other half of
// the fail-closed property: "this database has no status column" and "I could not
// find out" are different answers, and only the first may take the legacy reader.
//
// The probe fails on a handle that has not yet cached a conclusive answer - a fresh
// process, which is exactly when the question is asked. Treating that as "legacy"
// selects a reader that reports every account as active, so the frozen account below
// would be debited on the strength of a failed query.
func TestAdapter_UnreadableSchemaRefusesRatherThanAssumingLegacy(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "probe.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.DB().ExecContext(ctx, addStatusColumn); err != nil {
		t.Fatalf("apply the 0005 column: %v", err)
	}
	l := core.New(store)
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
	if _, err := store.DB().ExecContext(ctx, shadowPragmaTableInfo); err != nil {
		t.Fatalf("shadow the pragma function: %v", err)
	}

	// A fresh handle on the same file: no cached answer, and the probe is now broken.
	cold, err := sqlite.OpenRaw(ctx, path)
	if err != nil {
		t.Fatalf("open the cold handle: %v", err)
	}
	t.Cleanup(func() { _ = cold.Close() })
	if _, err := core.New(cold).Transfer(ctx, core.TransferCmd{
		Authorizer: "alice", From: a.ID, To: b.ID,
		Amount: 10, Currency: "USD", IdempotencyKey: "probe-down",
	}); err == nil {
		t.Fatal("a transfer out of a frozen account succeeded while the schema probe was failing")
	} else if errors.Is(err, core.ErrAccountNotFound) {
		t.Fatalf("the refusal must not be a misreport of the account: %v", err)
	}
	var postings int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE account_id = ?`, string(a.ID)).Scan(&postings); err != nil {
		t.Fatalf("count postings: %v", err)
	}
	if postings != 1 { // the funding credit, nothing else
		t.Fatalf("the refused transfer wrote %d extra postings", postings-1)
	}
}

// TestAdapter_MigrationLandingBetweenProbeAndWriteLockCannotStaleTheGuard drives the
// interleaving itself, which is what separates it from
// TestAdapter_StaleLegacyAnswerDoesNotSurviveTheMigration above. That test applies
// 0005 between two completed calls and proves the NEXT call re-probes. This one
// applies 0005 while a transfer is already inside InTx, in the interval between the
// schema probe and the acquisition of the write lock - the window a per-call re-probe
// does not reach, because the probe is the thing that goes stale.
//
// The interleave is forced by the write lock rather than by timing. Another
// connection opens BEGIN IMMEDIATE, applies 0005 and freezes the account, and holds
// the lock uncommitted. The transfer's pre-transaction reads see the pre-0005 schema
// (the ALTER is not committed) and pass, exactly as they would in a real migration
// window. Its InTx then cannot proceed past BEGIN IMMEDIATE until the migration
// commits - and the test ASSERTS it has not proceeded, so a scheduling accident that
// let the transfer finish first fails the test rather than passing it vacuously.
//
// With the probe before BeginTx, the transfer resumes holding hasStatus=false, reads
// the frozen account through the legacy reader's '' AS status, and debits it.
func TestAdapter_MigrationLandingBetweenProbeAndWriteLockCannotStaleTheGuard(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "interleave.db")
	store, err := sqlite.Open(ctx, path) // pre-0005: Open's embedded schema has no status column
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	l := core.New(store)
	sys := freezeAccount(t, l, "sys", true)
	a := freezeAccount(t, l, "alice", false)
	b := freezeAccount(t, l, "alice", false)
	if _, err := l.Transfer(ctx, core.TransferCmd{
		Authorizer: "sys", From: sys.ID, To: a.ID,
		Amount: 500, Currency: "USD", IdempotencyKey: "fund",
	}); err != nil {
		t.Fatalf("fund on the pre-0005 schema: %v", err)
	}

	// The migrating process: a separate handle, holding the write lock, with 0005
	// applied and the account frozen but NOT yet committed.
	migrator, err := sqlite.OpenRaw(ctx, path)
	if err != nil {
		t.Fatalf("open the migrator handle: %v", err)
	}
	t.Cleanup(func() { _ = migrator.Close() })
	migTx, err := migrator.DB().BeginTx(ctx, nil) // BEGIN IMMEDIATE via _txlock
	if err != nil {
		t.Fatalf("begin the migration: %v", err)
	}
	if _, err := migTx.ExecContext(ctx, addStatusColumn); err != nil {
		t.Fatalf("apply the 0005 column: %v", err)
	}
	if _, err := migTx.ExecContext(ctx,
		`UPDATE accounts SET status = 'frozen' WHERE id = ?`, string(a.ID)); err != nil {
		t.Fatalf("freeze inside the migration: %v", err)
	}

	// The transfer runs into that window. Its pre-transaction reads see the
	// uncommitted migration's absence and pass; its InTx blocks on the write lock.
	type outcome struct{ err error }
	finished := make(chan outcome, 1)
	go func() {
		_, terr := l.Transfer(ctx, core.TransferCmd{
			Authorizer: "alice", From: a.ID, To: b.ID,
			Amount: 10, Currency: "USD", IdempotencyKey: "during-migration",
		})
		finished <- outcome{terr}
	}()

	// Not a sleep for timing's sake: the transfer CANNOT complete while the write
	// lock is held, so completing here means it never entered the window and the
	// test would be proving nothing. Fail rather than continue.
	select {
	case got := <-finished:
		t.Fatalf("the transfer completed while the migration held the write lock (%v); the interleave never happened", got.err)
	case <-time.After(300 * time.Millisecond):
	}

	// 0005 lands. Everything the blocked transaction decides from here on must be
	// decided against THIS schema.
	if err := migTx.Commit(); err != nil {
		t.Fatalf("commit the migration: %v", err)
	}

	select {
	case got := <-finished:
		if !errors.Is(got.err, core.ErrAccountFrozen) {
			t.Fatalf("a frozen account was debited by a transaction that resolved the schema before taking the write lock: want ErrAccountFrozen, got %v", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transfer never resumed after the migration committed")
	}

	var postings int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE account_id = ?`, string(a.ID)).Scan(&postings); err != nil {
		t.Fatalf("count postings: %v", err)
	}
	if postings != 1 { // the funding credit, nothing else
		t.Fatalf("the refused transfer wrote %d extra postings", postings-1)
	}
}

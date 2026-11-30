-- 0005_account_status.sql -- adds account freeze/unfreeze state.
-- Additive only: one new column on accounts, no change to transfers, postings,
-- currencies, holds or reversals, so bootstrap parity (R16) holds for every table
-- but this one. This IS a chain event for accounts: a database already at 0004
-- gains a column it did not have (30-schema §3), which is why R16's existing
-- parity test (step-by-step vs fresh) remains the right proof this lands clean on
-- both a fresh build and an evolved one.
--
-- WHAT THIS RECORDS. `status` is the single source of truth for whether an account
-- may be a leg of a money-moving operation. 'active' (the default) behaves exactly
-- as every account does today; 'frozen' is the new state core's Ledger.FreezeAccount
-- sets and Ledger.UnfreezeAccount clears. Enforcement of what 'frozen' means (refuse
-- Transfer on either leg, refuse PlaceHold, still permit GetAccount/Balance/Statement)
-- is a core invariant (core.ErrAccountFrozen), NOT a constraint this migration can
-- express -- a CHECK can validate the column's own value but cannot see a concurrent
-- transfer row, so the enforcement lives in Go, same reasoning as R3 (insufficient
-- funds) living in core rather than in SQL.
--
-- WHY ALTER TABLE ADD COLUMN AND NOT A NEW TABLE. A side table (like holds or
-- reversals) would need a join on every balance/statement/transfer read just to learn
-- whether an account is frozen, on the single hottest path in the engine. A column on
-- accounts is one row lookup, already paid for by every GetAccount call.
--
-- WHY THIS MIGRATION IS IDEMPOTENT WITHOUT "IF NOT EXISTS" ON THE COLUMN ITSELF.
-- 0001-0004 are each re-runnable in raw SQL because every object they add is
-- `CREATE ... IF NOT EXISTS`. SQLite's ALTER TABLE has no such clause for ADD COLUMN
-- (confirmed against sqlite 3.54.1: `ALTER TABLE t ADD COLUMN IF NOT EXISTS x` is a
-- parse error, not a silently-accepted no-op) -- a second raw run of this exact
-- statement against an already-evolved accounts table fails with "duplicate column
-- name: status". That is not a gap this migration leaves open: `migrations/migrate.go`
-- applyNamed never lets that happen, because it is the actual idempotency mechanism
-- for every migration file, not a backstop behind the per-file SQL -- it checks
-- schema_migrations for this file's "0005" version BEFORE reading or executing the
-- file body at all (Apply and ApplyOne both), so a second Apply/ApplyOne against a
-- DB that already recorded 0005 is a true no-op: the ALTER TABLE statement below
-- never runs a second time. 0001-0004's per-statement IF NOT EXISTS is therefore
-- belt-and-braces on top of that same ledger, not a second independent mechanism --
-- this migration gets its idempotency (R14) from the one mechanism that was always
-- doing the real work.
ALTER TABLE accounts
  ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
  CHECK (status IN ('active', 'frozen'));

-- Serves "list every frozen account" / "is this account frozen" without a table scan.
-- Partial so the common case (overwhelmingly 'active') costs nothing to index.
CREATE INDEX IF NOT EXISTS idx_accounts_status_frozen
  ON accounts(status) WHERE status = 'frozen';

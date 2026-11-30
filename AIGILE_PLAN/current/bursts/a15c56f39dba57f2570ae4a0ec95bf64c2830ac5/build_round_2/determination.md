<!-- AIGILE-RECORD
kind: determination
stage: build
round: 2
schema_version: 1.1.0
superseded_by: none
-->

# Build round 2 determination: freeze-v4

**Reviewer:** the frozen profile's Reviewer seat, a different family from every builder.
**Verdict:** REQUEST_CHANGES - two Material, two Minor, four Observations. **All dispositioned; both Material acted.**

| ID | Severity | Disposition | Outcome |
|---|---|---|---|
| F1 | Material | **act** | The e2e harness wrote every response to a fixed `/tmp/e2e.body` - a symlink target under `curl -o`, and a collision between concurrent runs. The binary path had been fixed an hour earlier and this one left: a half-fix. Both now live in one `mktemp -d` the trap removes, with the database's `-wal`/`-shm` siblings. |
| F2 | Material | **act** | `InTx` resolved the schema probe BEFORE `BeginTx`, so a migration landing between the probe and `BEGIN IMMEDIATE` left a stale `hasStatus` inside an open write - the legacy reader supplies `'' AS status`, which core reads as ACTIVE, so a frozen account could be debited. |
| F3-F4 | Minor | **accept** | Non-blocking; no action named. |
| F5-F8 | Observation | **accept** | Non-blocking; no action named. |

## F2, and why the fix is a closure rather than a patch

The probe now runs on the transaction's own connection, under the lock. **That ordering is
the whole guarantee.** Migration 0005 is an `ALTER`, so it needs the write lock the
transaction already holds. There are therefore exactly two interleavings and no third: the
migration committed before our `BEGIN`, so the probe sees it; or it is blocked until our
`COMMIT`, in which case no status column existed at any instant of the transaction and the
legacy reader is correct for all of it. The answer is not merely fresh - it is **pinned for
the transaction's lifetime by the same lock that makes the transfer atomic**. Both premises
were verified empirically before the fix was written.

The same race existed in milder form on the read paths and was closed with it, at no cost in
the normal case: presence is monotonic, so a migrated database goes straight to the pool.

**The test drives the real interleave.** A second handle holds `BEGIN IMMEDIATE`, applies
0005 and freezes the account, and the test ASSERTS the transfer has not completed while the
lock is held - so a scheduling accident fails rather than passing vacuously. Red-first
against the old ordering: `want ErrAccountFrozen, got <nil>`.

## What the two rounds together say

This is the **third** consecutive round in which an independent seat found that a fix was
right about the case that produced the defect and incomplete about the case beside it:
the freeze guard, then the schema detection, then the schema detection's own fix. A
same-family reviewer passed the first of those at APPROVE-WITH-CONDITIONS.

The methodology's claim is that an independent review catches what the builder cannot see
about their own work. On this burst it did so three times running, and each catch was a
correctness defect in money-moving code.

## No further round

`/ag-ship` reviews the delta since this round's head under review economy.

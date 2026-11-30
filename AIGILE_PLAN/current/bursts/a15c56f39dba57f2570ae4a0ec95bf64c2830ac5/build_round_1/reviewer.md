<!-- AIGILE-RECORD
kind: reviewer
stage: build
round: 1
schema_version: 1.1.0
superseded_by: none
-->

# Operator review — burst `freeze-v4`

**Reviewer:** Zola Juma (Reviewer seat, Stream D)
**Burst base:** `dbc1e3e686d0fe4f2e9ba00d54d246df6fd33983`
**Reviewed head:** `93a8553` (integrated `dev`, fetched from the coordinator's clone)
**Scope:** `core/account.go`, `core/ledger.go`, `core/store.go`, `core/reversal.go` (read, unchanged),
`internal/sqlite/store.go`, `internal/sqlite/sqlite.go` (read, unchanged), `migrations/0005_account_status.sql`,
`tests/freeze_test.go`, `tests/replay_test.go`, `api/handler.go`, `api/handlers.go`, `api/types.go`, `api/errors.go`.

## Verdict: REQUEST-CHANGES

One Critical finding (F1) means a core, explicitly-documented safety property of
the freeze feature does not hold at the API boundary — the layer every real
client goes through. Everything else enforced in `core` and `internal/sqlite` is
sound and well tested. Fixing F1 is a small, contained change (one line in
`api/handlers.go`, gated by a new or reused admin-only check) plus the API-level
tests that should have existed to catch it.

## What I ran

```
go build ./...                       # clean
go vet ./...                         # clean
go test ./... -race -short -count=1  # ok: api, cmd/ledgerd, core, internal/sqlite, tests
```

All green. I also ran one targeted mutation check myself (not Amara's two): I
deleted the per-leg frozen check in `freezeGuardTx.InsertTransfer`
(`core/store.go`) and reran `go test ./core/... -run TestFreeze -v`. Exactly one
test failed — `TestFreeze_RefusesReversalTouchingAFrozenLeg` — matching that
test's own doc comment ("Delete that check and this test is the only thing in
the repo that fails"). The other `TestFreeze_*` tests in `core/` kept passing
because ordinary `Transfer`/`PlaceHold` calls are also refused by the early,
pre-transaction check in `ledger.Transfer`/`ledger.PlaceHold` — so they don't
depend on the `InsertTransfer` chokepoint to pass. That's expected, not a gap:
the reversal test is deliberately the one that isolates the chokepoint, because
`Reverse` has no pre-check of its own. I restored the file afterward (`git
status --short` is clean in this clone).

## Findings

### F1 — Critical — the account owner can freeze and unfreeze their own account via the API

**Evidence:** `api/handlers.go:299-329` (`freezeAccount`) and `api/handlers.go:334-363`
(`unfreezeAccount`) gate both endpoints with:

```go
if !h.isAllowedReader(principal, acc.Owner) {
    writeErr(w, r, http.StatusNotFound, "account_not_found", "account not found")
    return
}
```

`isAllowedReader` (`api/handler.go:110-112`) is:

```go
func (h *Handler) isAllowedReader(principal, owner core.PrincipalID) bool {
    return principal == owner || h.admins[principal]
}
```

— owner-or-admin, not admin-only. This directly contradicts the design this
burst itself recorded twice:

- `core/ledger.go:74-76` (the `AccountFreezer` doc comment, Amara/Stream A):
  "There is no authorizer parameter. Freezing is an OPERATOR action, not the
  owner's — an owner who could unfreeze their own account would make the
  control worthless... Who may call this is the api layer's gate."
- `tests/freeze_test.go:19-21` (Kofi/Stream B's own contract note, written
  against the coordinator's integrated core before this clone could compile):
  "No authorizer parameter: freezing is an operator action, not the account
  owner's (an owner who could unfreeze their own account would make the
  control worthless)."

Both building streams independently documented the intended invariant. The api
stream (Dakari) reused the D-D1 read-visibility gate (`isAllowedReader`,
owner-or-admin — correct for *reads*, so a non-owner gets 404 not 403) instead
of the admin-only gate the codebase already has and uses elsewhere for exactly
this kind of operator-only privilege (`h.admins[principal]` alone, as
`createAccount` does for `allow_negative` at `api/handlers.go:44`). The result:
any authenticated account owner can `POST /accounts/{id}/freeze` or `DELETE
/accounts/{id}/freeze` on their own account.

**Why it matters:** this is not a cosmetic gate miss. A freeze is meant to be an
operator-imposed control — e.g. a compliance or fraud hold the account owner
cannot lift. As shipped, the owner can unfreeze an account an operator froze (or
freeze their own account to dodge a pending obligation, e.g. a reversal window,
then unfreeze once it has lapsed). The control is enforceable against nobody it
was meant to bind.

**Why nothing caught it:** there is no API-level test file for freeze/unfreeze
at all. `grep -rln "freeze" api/*_test.go` returns nothing. `core`'s and
`internal/sqlite`'s freeze tests call `FreezeAccount`/`UnfreezeAccount`
directly — correctly, since authorization is explicitly out of core's scope —
so none of them could have seen this; the gap could only be caught at the API
layer, and nothing exercises that layer's gate for these two routes.

**Severity:** Critical. **Likelihood:** certain (not a race, not an edge case —
every call through the one and only code path exhibits it). **Novelty:** not
previously flagged in STATUS or the plan; both building streams' own comments
show the *intended* behavior was understood and then not implemented at the
boundary that owns authorization.

**Fix shape (described, not applied — out of my scope as reviewer):** gate
`freezeAccount`/`unfreezeAccount` on `h.admins[principal]` alone, not
`isAllowedReader`. Decide the 403-vs-404 question deliberately (D-D1 hides
*existence* from a non-owner reader; whether a non-admin owner should see 403
"forbidden" or 404 "not found" on their own account is a product choice the
plan didn't make, so state it rather than inheriting the read rule's answer by
accident). Add `api/freeze_test.go` covering: admin can freeze/unfreeze;
non-admin owner cannot (whatever status is chosen); non-owner non-admin gets
404; `ErrFreezeUnsupported` surfaces as 501 through a non-`FreezableLedger`.

### F2 — Medium — the plan's live e2e gate was not delivered

**Evidence:** the plan's Integration gate (`AIGILE_PLAN/current/bursts/.../round_0/plan.md`)
states: "a live `ledgerd` e2e proves freeze refuses a transfer with 409 and
unfreeze restores it." I found no such script or test:
`grep -rln "freeze" --include=*.sh .` and `find . -iname "*e2e*"` (outside
`.git`) both return nothing, and `cmd/ledgerd/` holds only `main.go`,
`wire.go`, `wire_test.go` — none mention freeze.

The property is covered indirectly: `tests/freeze_test.go` exercises the real
SQLite adapter (not a fake) through `core`, and `api`'s unit tests cover the
`ErrAccountFrozen` → 409 mapping in `coreErrorMap`. But a live-server HTTP round
trip was explicitly promised and isn't present, and per F1 above, a real e2e
exercising the actual freeze/unfreeze HTTP endpoints as a non-admin owner would
very likely have surfaced F1 itself.

**Severity:** Medium (verification-gate gap, not a shipped defect by itself) —
raised to flag that the one gate most likely to have caught F1 is the one that
didn't run.

### F3 — Low — `accountStatusColumn` detection is cached per `*sql.DB` for process lifetime

**Evidence:** `internal/sqlite/store.go:265-285`. `accountStatusKnown` is a
`sync.Map` keyed by `*sql.DB`, populated on first call and never invalidated.
If a long-running process's database were migrated to add the `status` column
*after* the adapter had already answered "no column" for that `*sql.DB` (e.g. an
operator runs migration 0005 against a live server's DB file out of band,
without restarting the process), every subsequent read/write on that `*sql.DB`
would keep using the legacy, no-status code path until restart — a
`SetAccountStatus` call would keep returning `ErrFreezeUnsupported` even though
the column now exists.

In practice this process is documented (`EnsureSchema`/`OpenRaw` doc comments,
`cmd/ledgerd.New`) to apply all migrations once at boot before serving traffic,
so the live-upgrade scenario isn't how this system is operated. I'm flagging it
as Low rather than ignoring it: the cache's only invalidation path is a process
restart, and that assumption isn't stated next to the cache itself — it's
inferred from the wiring. A one-line comment at `accountStatusColumn` noting
"invalidated only by restart; migrations must complete before `Open`/`OpenRaw`
is handed to a long-lived server" would make the assumption load-bearing on
purpose rather than by accident. Not blocking.

### F4 — Low — CHECK constraint / embedded schema divergence is intentional, not a defect (verified, not raised)

I checked this because `collision-v2`'s precedent (drift between `migrations/`
and the adapter's `embeddedSchema`) made it the obvious next place to look:
`internal/sqlite/sqlite.go`'s `embeddedSchema` `accounts` table has **no**
`status` column, unlike `migrations/0005`. This is not the same defect class.
`embeddedSchema` is documented and used **only** for the adapter's own
standalone tests (`sqlite.Open`); `cmd/ledgerd.New` boots via `OpenRaw` +
migrations exclusively, never `embeddedSchema` — this is the fix that already
shipped for the `collision-v2` incident, and it holds here too.
`internal/sqlite/freeze_test.go` deliberately tests both states (`migrated:
true/false`) against the real embedded schema, and the no-column path degrades
exactly as `core/store.go`'s `ErrFreezeUnsupported` reasoning promises: reads
return `''`→active, writes refuse. No action needed. (Recorded here so the
"reviewed and found sound" case is on record, not just the findings.)

## Things that are sound (verified, not just read)

1. **Total enforcement (plan question 1).** `core.New` is the *only* place a
   `FreezableLedger` is constructed (`cmd/ledgerd/wire.go:40` is the only
   non-test call site of `core.New`), and it unconditionally wraps the given
   `Store` in `freezeGuard`. Every `l.store.InTx` call site in `core/ledger.go`
   and `core/reversal.go` goes through `l.store`, which is always the guarded
   one — there is no second code path that reaches a raw, unguarded `Tx`. I
   verified this by grepping every `.InTx(` call site in non-test `.go` files
   (6 call sites, all inside `core`, all via `l.store` or `freezeGuard`
   itself) and separately by deleting the `InsertTransfer` leg of the guard and
   confirming exactly the predicted test failed (see "What I ran").
   `ReleaseHold` passing through unguarded is sound: it posts nothing and only
   frees reserved funds the account still cannot spend, since `InsertTransfer`
   and `InsertHold` remain guarded.

2. **`IsFrozen()` fails closed (plan question 2).** `core/account.go:72-76`:
   `s != "" && s != AccountActive`. Verified both by reading (the zero value
   and `"active"` are the only two values that return `false`; any garbage
   value, including a future, not-yet-defined status, returns `true`) and by
   `TestFreeze_UnrecognisedStatusFailsClosed` (`core/freeze_test.go:251-272`),
   which plants a bogus status string directly into the fake store and
   confirms both `Transfer` and `PlaceHold` refuse it.

3. **Adapter degradation is honest (plan question 3).** Verified above (F4) and
   by `TestAdapter_WithoutStatusColumnRefusesFreezeAndReadsAsActive`
   (`internal/sqlite/freeze_test.go:129`). A pre-0005 database never reads a
   frozen account as active, because there is no way to *write* frozen on it in
   the first place (`SetAccountStatus` refuses with `ErrFreezeUnsupported` when
   `!hasStatus`).

4. **C-3 replay backstop (plan question 5).** `core/store.go`'s
   `ReplayedTransferError` and `internal/sqlite/store.go:384-399`'s
   `guardedTxn.InsertTransfer` are correctly narrow:
   `isIdempotencyViolation` matches only on `"transfers.idempotency_key"` in
   the driver's message, so a transfers-PK collision or a postings-seq
   collision is not laundered into a false replay. The postings loop is inside
   the same call that returned the UNIQUE error, so no posting row is ever
   reached on the backstop path — nothing posts twice. `TestAdapter_InsertTransferReplaysOnIdempotencyViolation`
   exercises this directly against the real driver, and
   `TestReplay_SameKeyReturnsFirstTransferNoDoublePost` (`tests/replay_test.go`)
   independently proves the far more common fast-path replay (via
   `FindTransferByKey`, never reaching the backstop) returns the first transfer
   with exactly one row and one posting pair.

5. **CHECK constraint agreement (plan question 6).** `migrations/0005`'s
   `CHECK (status IN ('active', 'frozen'))` agrees with every write path:
   `AccountStatus.Normalised()` (`core/account.go`) is the only thing that ever
   produces a value handed to `SetAccountStatus`, and it collapses anything
   that isn't exactly `AccountActive` to `AccountFrozen` — so core can never
   ask the adapter to write a third value. `internal/sqlite/store.go:337`
   writes `string(status.Normalised())`, not the raw input.

6. **Test strength, spot-checked beyond Amara's two.** I deleted the
   `freezeGuardTx.InsertTransfer` check myself (see "What I ran") rather than
   trusting the doc comment's claim, and it held. I did not re-run Amara's
   reported pair; I verified a different one independently, which is stronger
   evidence than re-running hers would have been. `TestFreeze_RacingTransferLeavesLedgerBalanced`
   (`tests/freeze_test.go`) is a genuine race test (N concurrent transfers
   released together against a racing freeze) that asserts the outside-visible
   property rather than assuming which internal call site raises the refusal
   — it would survive either `Transfer`'s pre-check or `freezeGuard` alone
   being the enforcement point, which is the right level of specificity for an
   outcome-level test.

## Not independently re-verified

- Throughput/performance claims in commit messages (`maxOpenConns`,
  `accountStatusColumn` caching's stated reason) — plausible, not load-tested
  by me; out of scope for a correctness/authorization review and the task
  brief's explicit `-short` instruction.
- `web/` — untouched by this burst per the plan's own deferral; nothing to
  review there.

## Summary for the Orchestrator

| # | Finding | Severity | Status |
|---|---|---|---|
| F1 | API gates freeze/unfreeze owner-or-admin instead of admin-only; owner can freeze/unfreeze their own account | Critical | Open — fix + tests needed before ship |
| F2 | Plan-promised live e2e for freeze/unfreeze not delivered | Medium | Open |
| F3 | `accountStatusColumn` cache has no invalidation path beyond process restart; assumption undocumented at the cache | Low | Open, non-blocking |
| F4 | `embeddedSchema` lacks the `status` column | — | Verified intentional, no action |

**Recommendation:** REQUEST-CHANGES on F1 (one small fix + tests). F2 should be
delivered before this ships, or explicitly deferred with the Orchestrator's
sign-off given F1 is exactly the class of defect a real e2e would have caught.
F3 is a one-line comment, take it or leave it.

---

## Round 2 — 2026-11-30, re-review of the delta

**Delta reviewed:** `8331f40`, `dc5b781` (fix commits) against my Round-1 head
`93a8553`. My own Round-1 review landed as `fb5f040`.

**Branch note:** Round 1 was committed on a detached HEAD in this clone, so
`dev` here never moved and the coordinator could not find it without being
given the commit by name. This round is on a named branch, `review-delta`,
fetched from the coordinator's integrated `dev`, per their instruction.

### F1 — re-verified fixed, not taken on the fixer's word

**What changed:** `api/handlers.go` — both `freezeAccount` and `unfreezeAccount`
now gate on `h.admins[principal]` alone, after the existing `GetAccount` lookup
(so an unknown account id still 404s before the admin gate runs, for every
caller including an admin — unchanged from before, and unchanged by this fix).
Non-admin callers, owner and stranger alike, get `403 forbidden_admin_required`.

**Independent verification, not a read of the diff:**

1. I reverted the gate in my working tree (`api/handlers.go`, freeze path only)
   back to the Round-1 `isAllowedReader` check and reran
   `go test ./api/... -run TestFreeze -v`. `TestFreeze_Owner_403` and
   `TestFreeze_Stranger_403` both failed against the reverted code, exactly as
   the new test file claims ("written red"). Reverted back; `git status
   --short` is clean in this clone.
2. I ran `scripts/e2e-freeze.sh` myself, for real, against a live `ledgerd` on
   a freshly migrated SQLite database (`go build ./cmd/ledgerd`, migrations
   applied automatically by `cmd/ledgerd.New` on boot, no manual schema step
   needed). All 22 `check` lines printed `PASS`, exit 0, including the three
   negative cases: owner cannot freeze her own account (403), owner cannot
   unfreeze (403), stranger cannot freeze another's account (403), and an
   admin still can (200), with the account staying readable and provably
   unchanged across each refused call.
3. Full suite: `go build ./...`, `go vet ./...`, `go test ./... -race -short
   -count=1` — all green.

**F1 is discharged.** The regression test and the live e2e both independently
reproduce the original hole against the pre-fix code and both confirm it is
closed.

### The 403-vs-404 design choice — judged, not deferred

Dakari's reasoning: freeze/unfreeze is an admin-privilege question, not an
ownership one, so a non-admin owner and a non-admin stranger should get the
identical answer (403 `forbidden_admin_required`), matching the existing
mutation-endpoint idiom (`ErrUnauthorized` → 403, used by `Transfer`,
`PlaceHold`, `ReleaseHold` for a real account the caller may not touch) rather
than the D-D1 read-side idiom (404 for everything a non-owner touches, used by
`getBalance`, `getAvailable`, `getStatement` to avoid confirming an owned
account's existence to a non-owner on a *read*).

**I agree with this choice.** D-D1's reasoning is specifically about hiding
account existence from someone probing on the read path; it has no purchase
here, because the question freeze is gating is "are you an admin", which is
identical for a stranger and for the account's own owner — there is no
owner/non-owner distinction left to leak once ownership stops being the gate.
The 403 does confirm to a non-admin caller that the named account id exists
(where a 404 would not), but every other mutation endpoint in this API
already makes that same trade-off (`Transfer`, `PlaceHold`, `ReleaseHold` all
403 rather than 404 a real account the caller may not act on), account ids
are opaque server-minted tokens rather than guessable sequence numbers, and
the unknown-id case still 404s before the admin check ever runs — confirmed
by `TestFreeze_UnknownAccount_404`/`TestUnfreeze_UnknownAccount_404` and by
the live e2e. I see no reason to disagree with the Orchestrator's acceptance.

### F2 — re-verified delivered

`scripts/e2e-freeze.sh`, 22 assertions (`grep -c 'check "' scripts/e2e-freeze.sh`
→ 22), run against a real `ledgerd -admins=bank` process on a fresh, auto-
migrated database — not fakes, not the adapter in isolation. I ran it myself
(see above) rather than trusting the commit message's count or pass claim.
Confirmed it covers exactly the three negative cases my Round-1 F2 said were
missing (owner-freeze, owner-unfreeze, stranger-freeze, all expecting 403),
plus the full freeze/unfreeze/transfer/hold/C-3-replay happy path, status on
both the single-account read and the list, and that a frozen account stays
readable throughout.

**F2 is discharged.**

### New finding in the delta — the incidental Status-rendering fix

**Checked:** whether `toAccountResp`/`balanceResp` now calling
`Status.Normalised()` is the complete fix, per the coordinator's question —
is there any other render path still emitting the raw (possibly empty)
`Account.Status`, and does `omitempty` hide anything that matters on a
pre-0005 database.

**Finding: none — verified complete, not just re-read.**

- `grep -rn "\.Status\b" api/*.go` (excluding tests) shows exactly two render
  sites, `api/types.go:185` (`toAccountResp`, feeds both `accountResp` — used
  by `GET /accounts` and the list — and the freeze/unfreeze response bodies,
  which reuse `toAccountResp`) and `api/handlers.go:106` (`getBalance`'s
  `balanceResp`). Both call `.Normalised()`. There is no third site.
- `getAvailable`'s `balanceResp` leaves `Status` at its Go zero value (`""`)
  and the field carries `json:"status,omitempty"`, so it is omitted from the
  response entirely — per the plan, status was asked for on the single-
  account read and the list, not on `/available`, so this is deliberate, not
  an oversight, and I confirmed by reading `getAvailable` directly that it
  never sets the field.
- `accountResp.Status` (used by `toAccountResp`, i.e. the account-create
  response, `GET /accounts/{id}` is NOT this one — that's `balanceResp` — the
  list, and the freeze/unfreeze response) has **no** `omitempty`, so it always
  renders. Since `Normalised()` is a total function from any `AccountStatus`
  (including the zero value) onto exactly `"active"` or `"frozen"`, this
  field can never be empty regardless of whether the underlying database has
  migration 0005 applied — a pre-0005 database's adapter returns the
  zero-value status for every account (confirmed in Round 1, F4), and
  `Normalised("")` is `"active"`, so the wire contract is never affected by
  which schema version is under it.

No gap. I did not find a case where `omitempty` hides a status a caller
would need to see.

### F3 — I do not disagree with carrying it to probe

Non-blocking per my Round-1 scoring (Low), and the coordinator's call to defer
rather than fix now is reasonable: it is a cache-invalidation assumption that
only matters under an operational scenario (migrating a live, already-serving
process's database file out of band) this system does not currently support
or document as supported. Worth a one-line comment at `accountStatusColumn`
before this class of question comes up again, but not worth blocking ship on.

## Updated verdict: APPROVE-WITH-CONDITIONS

**Conditions:**

1. None blocking for F1/F2 — both are discharged on independent verification,
   not the fixer's word: the regression test and the live e2e both
   reproduce-then-close the original hole, and I ran the e2e myself rather
   than trusting its reported pass.
2. F3 (Low, cache-invalidation assumption in `accountStatusColumn` undocumented)
   carries to probe as agreed — not a condition of shipping this burst, but
   should not be silently dropped there either.

No new Critical/High/Medium finding in the delta. The 403-vs-admin-gate design
choice is sound and I have stated my independent agreement with it rather than
deferring to the Orchestrator's acceptance alone.

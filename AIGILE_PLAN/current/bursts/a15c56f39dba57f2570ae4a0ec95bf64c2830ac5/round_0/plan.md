<!-- AIGILE-RECORD
kind: plan
stage: plan
round: 0
schema_version: 1.1.0
superseded_by: none
-->

<!-- SECTION: plan/do -->
## Burst Plan
**Goal:** An account can be frozen and unfrozen, a frozen account refuses every money-moving operation while still being readable, and the deferred C-3 replay backstop lands in `InsertTransfer`.
**CHARTER alignment:** double-entry integrity (Hard Spec) - a freeze must not be enforceable by convention in the api layer alone, or a direct core caller bypasses it.
**Streams:** three building, one reviewing.

### Instruction

The Orchestrator, 2026-11-30: "we were to do another test for multi-user since we had done some fixes" - the burst exists to exercise the multi-user substrate against canonical v16.24, and the feature is the vehicle. Named with it: `C-3`, the replay backstop deferred at `build-v1`.

### Which stream discharges each clause of the instruction

| Clause | Stream |
|---|---|
| exercise the multi-user substrate against v16.24 | A, B, C and D - four operators in four clones, each minting its own claim |
| the C-3 replay backstop | A |
| a feature worth the exercise | A, B, C |

### Stream A - Core freeze and the replay backstop
- Scope (files WRITTEN):
  - `core/account.go`
  - `core/ledger.go`
  - `core/store.go`
  - `internal/sqlite/store.go`
- Excluded: `api/`, `migrations/`, `web/`, every `*_test.go` outside `core/`
- Exports: `Account.Status`, `AccountStatus` with `AccountActive`/`AccountFrozen`, `ErrAccountFrozen`, `Ledger.FreezeAccount`/`UnfreezeAccount`, and the `Store`/`Tx` methods they need. Every money-moving core path (`Transfer`, `PlaceHold`, `ReverseEntry`) refuses a frozen account on either leg. `InsertTransfer` maps the idempotency UNIQUE violation to a replay of the existing transfer (C-3) rather than an error.
- Dependency: none.
- Executor: architect
- Work class: system-design
- Escalation: the seam is the one every other stream compiles against, and A also discharges a deferred defect in the adapter.

### Stream B - Migration and tests
- Scope (files WRITTEN):
  - `migrations/0005_account_status.sql`
  - `tests/freeze_test.go`
  - `tests/replay_test.go`
- Excluded: `core/`, `api/`, `web/`, every other migration
- Exports: migration 0005 adds `status` to `accounts`, NOT NULL defaulting to `active`, idempotent; a concurrency test proving a freeze racing a transfer leaves the ledger balanced; a replay test proving a duplicate idempotency key returns the first transfer and posts nothing twice.
- Dependency: Stream A's exported names (compiles against them; written in parallel from the contract above).
- Executor: builder
- Work class: implement

### Stream C - API surface
- Scope (files WRITTEN):
  - `api/handler.go`
  - `api/handlers.go`
  - `api/types.go`
- Excluded: `core/`, `migrations/`, `web/`, `tests/`
- Exports: `POST /accounts/{id}/freeze` and `DELETE /accounts/{id}/freeze`, both owner-or-admin; `status` surfaced on `GET /accounts/{id}` and in the list; `ErrAccountFrozen` mapped to 409 with a stable code.
- Dependency: Stream A's exported names.
- Executor: builder
- Work class: implement

### Stream D - Independent review
- Scope (files WRITTEN):
  - `docs/operators-review-freeze-v4.md`
- Excluded: every source file - a reviewer writes no code.
- Exports: a verdict over the built diff, with every finding scored.
- Dependency: A, B and C complete.
- Executor: runner
- Work class: diagnose

**Shared files:** none. The four written sets are pairwise disjoint, deliberately: the same-file collision was proved at `collision-v2` and is not what this burst is testing.
**Integration gate:** `go build ./...`, `go vet ./...`, `go test ./... -race` green; migration 0005 applies to a fresh database and to a database already at 0004; a live `ledgerd` e2e proves freeze refuses a transfer with 409 and unfreeze restores it; Stream D's verdict recorded.
**Deferred to next Burst:** the web surface for freeze (`web/` is untouched - the api is the contract and the UI follows once it is stable).

## How it works

A freeze is a state on the account, enforced in core. The api layer may not be the only place that refuses, because a direct core caller would then move money out of a frozen account; that is why `Status` sits on `Account` and every money-moving core path checks it. Reads are deliberately unaffected: a frozen account must still be inspectable, or an operator cannot see why it was frozen.

The replay backstop is the same shape of argument. `InsertTransfer` already carries a UNIQUE constraint on the idempotency key, and the adapter returned its violation as an error, so a retried request got a 500 where it should have got the original transfer. Mapping the violation to a read of the existing transfer makes the retry idempotent at the layer that owns the constraint.

<!-- SECTION: plan/why -->
Enforcement in core rather than in the handler is non-negotiable because `build-v1` already found this class once: the C-1 finding was a defect the fakes hid, caught only when a test ran against the real adapter. A rule enforced one layer above the data is a rule the next caller does not know about.
<!-- /SECTION: plan/why -->

## Integration

Four operators build in four clones on the same `dev` branch, each minting a signed claim at the Planning -> Producing capture base. The coordinator integrates by fetching each clone and taking only that operator's declared scope.
<!-- /SECTION: plan/do -->

<!-- SECTION: plan/provenance -->
## Alternatives considered and discarded

**Enforce the freeze in the api layer only.** Discarded: a direct core caller bypasses it, and `build-v1`'s C-1 finding is the precedent for a rule that lived above the data being wrong in exactly this way.

**A deliberate same-file collision between two streams.** Discarded: `collision-v2` already proved the overlap gate, the non-fast-forward rejection and a real merge resolution. This burst is testing the claim and independence machinery against v16.24, which disjoint streams exercise just as well and without spending the burst on a merge.

**Fold the web surface in.** Discarded: `web/` would be a fourth building stream with a dependency on an api contract written in the same burst, and the burst's purpose does not need it.
<!-- /SECTION: plan/provenance -->

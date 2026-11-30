<!-- AIGILE-RECORD
kind: probe-report
stage: probe
round: none
schema_version: 1.1.0
superseded_by: none
-->

# Probe: freeze-v4

**Verdict: PASS.**

## Gates

| Gate | Result | Evidence |
|---|---|---|
| Build | PASS | `go build ./...` clean |
| Vet | PASS | `go vet ./...` clean |
| Full suite, race | PASS | `go test ./... -race -count=1`, all five packages, `tests` 525.2 s including the throughput leg `-short` skips |
| Live e2e | PASS | `scripts/e2e-freeze.sh`, 22/22 against a real `ledgerd` on a migrated database |
| Independent review | PASS | Two rounds, `docs/operators-review-freeze-v4.md`; round 1 REQUEST-CHANGES on a Critical, round 2 APPROVE-WITH-CONDITIONS |
| Double-entry invariant | PASS | `failed_invariants` 0 in every row of every throughput run |

## What the burst delivered

Account freeze and unfreeze, enforced in core by a `freezeGuard` wrapped around the `Store`
at the single constructor, so every money-moving write refuses a frozen account on either
leg whichever engine path reaches it - including `core/reversal.go`, which carries no check
of its own. Reads are untouched: a frozen account stays inspectable. The API gates it
admin-only. Migration 0005 adds the column; the adapter detects it and never creates it.

The C-3 replay backstop, deferred at `build-v1`, lands with it: `InsertTransfer` maps the
idempotency UNIQUE violation to a replay of the existing transfer rather than a 500.

## The finding the plan did not contain

**The API gated freeze on owner-or-admin, so an account owner could lift the control over
their own account.** Both building streams had documented the opposite invariant
independently, in near-identical words; the architect deliberately left authorisation to the
API layer, and the API layer let the owner through. The defect was in the seam between two
correct streams. Three green suites, four operators and the coordinator's own 19-assertion
e2e all passed over it - the e2e because it called freeze only as the admin, and a test that
exercises only the authorised principal cannot find an authorisation hole.

Found by the independent reviewer, who holds no claim on any source file in this burst.
Fixed red-first; the e2e now carries the negative cases and is 22 assertions.

**Both named deliverables were green but unproven until late.** Neither the reversal
chokepoint nor the C-3 adapter path had a committed test: every replay test reaches
`InsertTransfer` through the engine, where the fast-path lookup always wins first, so none
could force the UNIQUE violation. The builder reported this about his own work, unprompted.
Both are now bound by mutation-checked tests.

## Carried, not closed

- **F3 (Low):** `accountStatusColumn`'s detection cache has no invalidation beyond process
  restart, and the "migrations complete before serving" assumption is not stated at the cache.
  The reviewer's one condition is that this is not silently dropped. It is not.
- **Throughput:** four paired runs reversed direction between pairs, so no regression is
  separable from the noise and neither is its absence. `docs/throughput-freeze-v4.md` carries
  the figures, the discarded saturated reading, and what would settle it.
- **AGV-002:** HAV capture is not wired in operator clones; both halves live in canonical.

## Multi-user substrate, exercised

Four signed operators in four clones on one branch. Claims minted at the capture base and
scoped to each operator's declared globs; the dispatch guard refused a model above its
stream's rung with no stated escalation; `ag-assign` refused to go outward-facing without
`--yes`; `git stash` was blocked across worktrees during a real rebase; one operator found a
file in no stream's claim and reported it rather than writing outside scope.

Two canonical defects came out of it, both since fixed in canonical: `AGV-400` (a closed
burst's claim decided the plan-store axis - three of four clones wrote this burst's plan
into a burst that closed nineteen days earlier) and `AGV-401`.

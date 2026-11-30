<!-- AIGILE-RECORD
kind: determination
stage: build
round: 1
schema_version: 1.1.0
superseded_by: none
-->

# Build round 1 determination: freeze-v4

Two reviewers read this burst, and the difference between them is the finding.

## Round 1a - the operator reviewer (Zola), same family as the coordinator

Verdict REQUEST-CHANGES, then APPROVE-WITH-CONDITIONS after the fix.

| ID | Severity | Disposition | Outcome |
|---|---|---|---|
| F1 | Critical | **act** | The API gated freeze/unfreeze on `isAllowedReader` (owner-or-admin), so an account owner could freeze and unfreeze their own account - proved on a live server, 200 both ways. Gated on `h.admins[principal]` alone; `api/freeze_test.go` written red. |
| F2 | Medium | **act** | The plan-promised live e2e did not exist in the tree he held. `scripts/e2e-freeze.sh` committed, 22 assertions, including the negative cases that would have caught F1. |
| F3 | Low | **superseded** | "The status-column cache has no invalidation beyond process restart." Correct as far as it goes, and the independent seat found the same code to be a fail-OPEN bypass - see G1. Dispositioned there, not here. |
| F4 | - | **no action** | `embeddedSchema` lacking `status` looked like drift; verified intentional. |

## Round 1b - the frozen profile's Reviewer seat, a different family

Verdict REQUEST_CHANGES. **It found two defects the same-family reviewer had graded Low or
missed entirely, in code he had already read.**

| ID | Severity | Disposition | Outcome |
|---|---|---|---|
| G1 | Critical | **act** | `accountStatusColumn` returned `false` on a probe error and cached `false` on a genuine absence; either took the legacy reader, which supplies `'' AS status`, which `IsFrozen()` reads as ACTIVE. A frozen account could be debited - by a transient probe error, or indefinitely by a process that cached the pre-0005 answer. Now three answers: present caches, conclusively absent never caches, unknown aborts before `BeginTx`. |
| G2 | Material | **act** | The C-3 backstop returned `ReplayedTransferError` as a successful replay for ANY `(owner, idempotency_key)` violation, so a key reused with different parameters got a 200 carrying a different transfer instead of a 409. R4 violation. `replayOutcome` is now the single rule both paths use. |
| G3 | Low | **act** | `mktemp -u` in the e2e harness reserves a name and deletes it, a predictable-path race, and the binary leaked - ten had accumulated in `/tmp`. Fixed with the trap. |
| F3 | Minor | **accept** | Non-blocking; the reviewer named no action. |
| F4 | Minor | **accept** | As F3. |
| F5 | Observation | **accept** | As F3. |
| F6 | Observation | **accept** | As F3. |
| F7 | Observation | **accept** | Raised by the independent seat in the same pass; non-blocking in a toy test vehicle whose purpose is exercising the multi-user substrate, and the reviewer named no action. |
| F8 | Observation | **accept** | As F7. |

**On F7 and F8 appearing here.** Both were dispositioned against round 2 first, which was
wrong: they were raised in the round the gate binds them to, and a disposition recorded
against the wrong round leaves the right one incomplete. The gate caught it by name.

## What this round says about the burst

**The independence that mattered was family, not claim-holding.** Zola held no claim on any
source file and was genuinely independent in that sense; he found the Critical in the API
layer. He also read `internal/sqlite/store.go`, called its cache a Low non-blocking nit, and
moved to APPROVE. A reviewer sharing no priors read the same function and saw a fail-open
bypass of the control the whole burst exists to build. The gate that refused to accept Zola's
review as the profile's independent seat was right to.

**A mutation check is not a complement check.** The C-3 test was mutation-checked and still
missed G2: the mutation proved the test detects the behaviour's REMOVAL; nothing proved it
covers the behaviour's complement. Both G1 and G2 fixes carry complement tests for that
reason.

**No further round is drawn by these fixes.** The delta goes to `/ag-ship` under review
economy.

<!-- AIGILE-RECORD
kind: reviewer
stage: build
round: 2
schema_version: 1.1.0
superseded_by: none
-->

ag_active_driver: .aigile/active-driver is 'openai' but STATUS stream executor is 'runner'; using STATUS
ag_active_driver: .aigile/active-driver is 'openai' but STATUS stream executor is 'runner'; using STATUS
ag-resolve-role: NOTE - detected host access method 'claude-cli' differs from the profile's declared Builder seat access method 'codex-cli'. This engagement is being run from a harness its profile did not anticipate; this is surfaced, not reconciled.
ag-opencode-dispatch: opencode-go/deepseek-v4.1-flash does not offer the variant 'medium' (offers: low, high, max), so it is not sent. Set AG_OPENCODE_VARIANT to one of those, or to '' for the model's default.
  opencode: stall bound 300s, hard ceiling 3600s
  opencode:     0s  waiting     0 chunk(s)
  opencode:    15s  inbox.delivered  0 chunk(s)
  opencode:    30s  reasoning.delta  78 chunk(s)
  opencode:    45s  reasoning.delta  190 chunk(s)
  opencode:    60s  reasoning.delta  307 chunk(s)
  opencode:    75s  reasoning.delta  426 chunk(s)
  opencode:    90s  reasoning.delta  550 chunk(s)
  opencode:   105s  reasoning.delta  672 chunk(s)
  opencode:   120s  reasoning.delta  796 chunk(s)
  opencode:   135s  reasoning.delta  914 chunk(s)
  opencode:   150s  usage.updated  981 chunk(s)
  opencode:   165s  reasoning.delta  1069 chunk(s)
  opencode:   180s  reasoning.delta  1146 chunk(s)
  opencode:   195s  reasoning.delta  1249 chunk(s)
  opencode:   210s  reasoning.delta  1374 chunk(s)
  opencode:   225s  reasoning.delta  1494 chunk(s)
  opencode:   240s  reasoning.delta  1611 chunk(s)
  opencode:   255s  reasoning.delta  1729 chunk(s)
  opencode:   270s  reasoning.delta  1848 chunk(s)
  opencode:   285s  reasoning.delta  1960 chunk(s)
  opencode:   300s  reasoning.delta  2072 chunk(s)
  opencode:   315s  reasoning.delta  2179 chunk(s)
  opencode:   330s  reasoning.delta  2296 chunk(s)
  opencode:   345s  reasoning.delta  2413 chunk(s)
  opencode:   360s  reasoning.delta  2532 chunk(s)
  opencode:   375s  reasoning.delta  2652 chunk(s)
  opencode:   390s  reasoning.delta  2774 chunk(s)
  opencode:   405s  reasoning.delta  2893 chunk(s)
  opencode:   420s  reasoning.delta  3004 chunk(s)
  opencode:   435s  reasoning.delta  3126 chunk(s)
  opencode:   450s  reasoning.delta  3244 chunk(s)
  opencode:   465s  reasoning.delta  3365 chunk(s)
  opencode:   480s  reasoning.delta  3487 chunk(s)
  opencode:   495s  reasoning.delta  3610 chunk(s)
  opencode:   510s  reasoning.delta  3731 chunk(s)
  opencode:   525s  reasoning.delta  3853 chunk(s)
  opencode:   540s  reasoning.delta  3974 chunk(s)
  opencode:   555s  reasoning.delta  4093 chunk(s)
  opencode:   570s  reasoning.delta  4210 chunk(s)
  opencode:   585s  reasoning.delta  4326 chunk(s)
  opencode:   600s  reasoning.delta  4448 chunk(s)
  opencode:   615s  reasoning.delta  4556 chunk(s)
  opencode:   630s  reasoning.delta  4673 chunk(s)
  opencode:   645s  reasoning.delta  4785 chunk(s)
  opencode:   660s  reasoning.delta  4910 chunk(s)
  opencode:   675s  reasoning.delta  5028 chunk(s)
  opencode:   690s  reasoning.delta  5149 chunk(s)
  opencode:   705s  reasoning.delta  5273 chunk(s)
  opencode:   720s  reasoning.delta  5393 chunk(s)
  opencode:   735s  reasoning.delta  5503 chunk(s)
  opencode:   750s  reasoning.delta  5627 chunk(s)
  opencode:   765s  reasoning.delta  5747 chunk(s)
  opencode:   780s  text.delta  5858 chunk(s)
Scope note: I reviewed the source diff, the probe report, the test-registry change, and the core/adapter context needed to settle the freeze and migration behaviour.

## Findings

### F1 — The e2e harness writes every response to a fixed `/tmp/e2e.body`

`scripts/e2e-freeze.sh` writes every HTTP response to the literal path `/tmp/e2e.body` in `req` (lines 27 and 29) and reads it back in `check` (line 34). On a shared `/tmp`, `curl -o` follows a pre-created symlink, so a local attacker can make the run truncate or overwrite any file writable by the invoking user (CWE-377). Two concurrent e2e runs also overwrite each other’s body, so a real failure can become a confusing PASS/FAIL. The script already uses `mktemp` for `BIN` and explicitly cites reviewer F3, so this fixed path is inconsistent with its own safety model.

SCORE: id=F1 | severity=Material | likelihood=3 | evidence=confirmed | novelty=4

LARGER_RECOMMENDATION: Generate the response body with a per-run `mktemp`, trap-remove it, and add a concurrent-invocation check to the e2e harness. | scripts/e2e-freeze.sh (`req`, `check`, EXIT traps) | Run two e2e instances concurrently and verify independent results; pre-create `/tmp/e2e.body` as a symlink to a scratch target and confirm the script no longer follows it.

BEGIN_PATCH F1
--- a/scripts/e2e-freeze.sh
+++ b/scripts/e2e-freeze.sh
@@ -8,9 +8,10 @@
 # mktemp WITHOUT -u: -u only reserves a name and deletes it, so anything could take
 # the path between the reserve and the build (reviewer F3). The file is created here
 # and removed by the trap, along with the database the run writes.
 BIN="$(mktemp /tmp/ledgerd-XXXXXX)" || exit 1
-trap 'rm -f "$BIN" "$DB"' EXIT
+BODY="$(mktemp /tmp/e2e-body-XXXXXX)" || exit 1
+trap 'rm -f "$BIN" "$BODY" "$DB"' EXIT
 go build -o "$BIN" ./cmd/ledgerd || exit 1
 "$BIN" -db "$DB" -addr "127.0.0.1:$PORT" -admins=bank &
 SRV=$!
-trap 'kill $SRV 2>/dev/null; rm -f "$BIN" "$DB"' EXIT
+trap 'kill $SRV 2>/dev/null; rm -f "$BIN" "$BODY" "$DB"' EXIT
@@ -24,7 +25,7 @@
   local -a h=(-H "Authorization: Bearer $t")
   [ -n "$k" ] && h+=(-H "Idempotency-Key: $k")
   if [ -n "$b" ]; then
-    curl -sS -o /tmp/e2e.body -w '%{http_code}' -X "$m" "$B$p" "${h[@]}" -H 'Content-Type: application/json' -d "$b"
+    curl -sS -o "$BODY" -w '%{http_code}' -X "$m" "$B$p" "${h[@]}" -H 'Content-Type: application/json' -d "$b"
   else
-    curl -sS -o /tmp/e2e.body -w '%{http_code}' -X "$m" "$B$p" "${h[@]}"
+    curl -sS -o "$BODY" -w '%{http_code}' -X "$m" "$B$p" "${h[@]}"
   fi
@@ -31,5 +32,5 @@
 }
 fail=0
 check() { # label expected actual
-  if [ "$2" = "$3" ]; then echo "PASS  $1 ($3)"; else echo "FAIL  $1: expected $2 got $3 :: $(head -c 200 /tmp/e2e.body)"; fail=1; fi
+  if [ "$2" = "$3" ]; then echo "PASS  $1 ($3)"; else echo "FAIL  $1: expected $2 got $3 :: $(head -c 200 "$BODY")"; fail=1; fi
 }
END_PATCH

### F2 — The schema probe is outside the write transaction, leaving a migration-window TOCTOU

`internal/sqlite/store.go` resolves `hasStatus` with `accountStatusColumn(ctx, s.db)` and only then calls `s.db.BeginTx` (the `InTx` hunk, roughly lines 26–30). Between the probe and `BEGIN IMMEDIATE`, another process can commit migration 0005 and freeze an account. The transaction is then built with `guardedTxn{hasStatus: false}`, whose `GetAccount` selects `selectAccountLegacy` (shown in the same diff), and the legacy status path must answer active: `TestAdapter_WithoutStatusColumnRefusesFreezeAndReadsAsActive` requires a transfer on a pre-0005 schema to succeed, so the guard cannot refuse there. A transfer from or to an account frozen before this transaction began can therefore post, defeating the freeze in exactly the migration window F3 was meant to close.

`TestAdapter_StaleLegacyAnswerDoesNotSurviveTheMigration` only proves the next call re-probes; it does not interleave the migration between the probe and `BeginTx`.

SCORE: id=F2 | severity=Material | likelihood=2 | evidence=traced | novelty=5

LARGER_RECOMMENDATION: Resolve the `accounts.status` capability through the open transaction (or under the write lock after `BEGIN IMMEDIATE`) so the schema answer and the writes share one snapshot; keep the positive-only cache, and add a deterministic test seam to apply 0005 and freeze from a second connection between the pre-check and `BEGIN`. | internal/sqlite/store.go (`InTx`, `accountStatusColumn`, `guardedTxn`), internal/sqlite/freeze_test.go | Add the interleaving test and assert the transfer returns `ErrAccountFrozen` with zero new postings; also run with a one-connection pool to catch a naive reorder that probes a different pooled connection and deadlocks.

No patch: the probe must move onto the `*sql.Tx` (or a querier helper), which changes `accountStatusColumn`’s querier/cache signature and needs a test seam; simply moving the existing call after `BeginTx` would still query `s.db` on another connection.

### F3 — A retry of an already-posted transfer is refused after the account is frozen

`core/ledger.go` checks `from.Frozen() || to.Frozen()` before the `InTx` block, so it runs before `FindTransferByKey`. A client that retries a transfer that already committed, after an operator freezes either leg, gets `ErrAccountFrozen` (409) instead of the original 200 replay. R4’s guarantee is that an identical key returns the original transfer; the fast path and the C-3 backstop both enforce that, but the early freeze check shadows them. The e2e only replays after unfreezing, so it does not cover this.

SCORE: id=F3 | severity=Minor | likelihood=3 | evidence=traced | novelty=4

LARGER_RECOMMENDATION: Resolve the R4 replay before the freeze refusal, or only apply the early freeze check when `FindTransferByKey` misses; the guard’s `InsertTransfer` still refuses any genuinely new write. Add the post → freeze → same-key retry case. | core/ledger.go (`Transfer`), tests/replay_test.go | `go test ./tests ./core -run 'Replay|Freeze'`; assert `Replayed=true`, the original transfer ID, and exactly one transfer/posting pair.

No patch: this is a semantics decision (refuse every command while frozen versus honour an already-committed replay); it needs a chosen contract and a test, not a one-line edit.

### F4 — The certifying runner can report cached test results

`scripts/go-test-run:22` runs `go test -race -short -json` without `-count=1`. Go caches successful test results and replays the cached JSON for an unchanged tree, so a second receipt can print the same `N pass` trailer without executing the tests. The probe report’s own full-suite command uses `-count=1`.

SCORE: id=F4 | severity=Minor | likelihood=3 | evidence=traced | novelty=3

BEGIN_PATCH F4
--- a/scripts/go-test-run
+++ b/scripts/go-test-run
@@ -19,7 +19,7 @@
 tmp=$(mktemp)
 trap 'rm -f "$tmp"' EXIT
 rc=0
-go test -race -short -json "$@" > "$tmp" || rc=$?
+go test -race -short -count=1 -json "$@" > "$tmp" || rc=$?
 cat "$tmp"
 passed=$(jq -rs '[.[] | select(.Action=="pass" and .Test != null and (.Test | test("/") | not))] | length' "$tmp")
 failed=$(jq -rs '[.[] | select(.Action=="fail" and .Test != null and (.Test | test("/") | not))] | length' "$tmp")
END_PATCH

### F5 — `tests/freeze_test.go` calls `t.Fatalf` from the freezer goroutine

`freezeAcct` is invoked inside the freezer `go func` and calls `t.Fatalf` on error. `testing.T.FailNow` must be called from the goroutine running the test; from a child goroutine it calls `runtime.Goexit` only on that goroutine. The test marks itself failed but continues into the invariant/assertion phase with an account that may not be frozen.

SCORE: id=F5 | severity=Observation | likelihood=2 | evidence=confirmed | novelty=3

No patch: the helper is shared by several tests; return the error from `freezeAcct` and assert it on the test goroutine rather than duplicating a fatal path.

### F6 — The admin gate runs after `GetAccount`, so non-admins can probe account existence

In `api/handlers.go`’s `freezeAccount`/`unfreezeAccount`, `GetAccount` runs before `h.admins[principal]`. A non-admin gets 404 for an unknown id and 403 `forbidden_admin_required` for an existing one, so the admin-only endpoint becomes an existence oracle for any authenticated principal; the old owner-or-admin gate returned 404 for every non-owner. The comment deliberately chooses the mutation-endpoint idiom, and Transfer/PlaceHold already expose the same distinction, so this is a contract trade-off rather than a new class of leak. If D-D1’s non-disclosure is meant to cover this endpoint, check admin first and return 403 for every non-admin, then 404 for an unknown id only after the admin gate.

SCORE: id=F6 | severity=Observation | likelihood=2 | evidence=confirmed | novelty=3

No patch: the current tests explicitly assert the 403/404 split; changing it is an API-contract decision, not a mechanical fix.

### F7 — The e2e trap unconditionally deletes the caller-supplied database

`scripts/e2e-freeze.sh:12,16` removes `$DB` on every exit, including when the caller passed an existing database and when `go build` fails before `ledgerd` touches it. The script’s comment assumes the DB is disposable. Prefer creating the DB path inside the script with `mktemp`, or record whether the path existed and remove only a database the run created.

SCORE: id=F7 | severity=Observation | likelihood=2 | evidence=confirmed | novelty=3

### F8 — The two new replay tests contradict each other about the backstop

`tests/replay_test.go:6-8` says `TestR4_ConcurrentReplaySameKey` exercises the UNIQUE `(owner, idempotency_key)` backstop. `internal/sqlite/freeze_test.go:11-16` says both `tests/replay_test.go` and that concurrent test never reach the backstop because the fast-path lookup wins under the write lock, and only a direct `Tx.InsertTransfer` call does. The sqlite test is the one that actually drives the backstop; the replay-test comment should be corrected so a future maintainer does not remove the only real backstop test on the strength of the wrong claim.

SCORE: id=F8 | severity=Observation | likelihood=2 | evidence=confirmed | novelty=2

VERDICT: REQUEST_CHANGES — two Material issues remain: the e2e harness writes through a predictable `/tmp` path, and `InTx` resolves the freeze capability before the write transaction, leaving a migration-window TOCTOU that can post against a just-frozen account; the idempotency-after-freeze, runner-cache, and test-hygiene items are non-blocking follow-ups.

FILES_INSPECTED:
.aigile/manifests/dbc1e3e686d0fe4f2e9ba00d54d246df6fd33983.events.jsonl
.aigile/test-suites.tsv
AIGILE_PLAN/current/bursts/a15c56f39dba57f2570ae4a0ec95bf64c2830ac5/probe-report.md
api/freeze_test.go
api/handlers.go
api/types.go
core/freeze_test.go
core/ledger.go
internal/sqlite/freeze_test.go
internal/sqlite/store.go
migrations/0005_account_status.sql
scripts/e2e-freeze.sh
scripts/go-test-run
tests/freeze_test.go
tests/replay_test.go
.aigile/manifests/dbc1e3e686d0fe4f2e9ba00d54d246df6fd33983.json
AIGILE_STATUS.md
docs/operators-review-freeze-v4.md
docs/throughput-freeze-v4.md
core/account.go
core/store.go
migrations/migrate.go
cmd/ledgerd/main.goag-manifest: seat_usage recorded for burst dbc1e3e686d0fe4f2e9ba00d54d246df6fd33983 (Reviewer/opencode-go/msg_22d96f476001aPaUWwK15mWAla, coverage=observed)
ag-manifest: seat_usage Reviewer opencode-go deepseek-v4.1-flash 194.7K tok $0.0000 (provider-recorded)ag-review: the reviewer offered 2 patch(es), extracted to /home/work/p33/toy_projects/ledger-wallet/ledger/.aigile/review-patches/20261130T180343Z-3767837
  These are OFFERS. Nothing has been applied; the index is /home/work/p33/toy_projects/ledger-wallet/ledger/.aigile/review-patches/20261130T180343Z-3767837/offers.tsv.
ag-review: the plan store refused the critique (exit 85): AG_PLAN_STORE_ERROR: /home/work/p33/toy_projects/ledger-wallet/ledger/AIGILE_PLAN/current/bursts/a15c56f39dba57f2570ae4a0ec95bf64c2830ac5/build_round_1/reviewer.md is occupied. The store is write-once; `scripts/ag-plan-store supersede` is the only other way to put content at an occupied address, and it is explicit on purpose.
ag-review: critique saved to /home/work/p33/toy_projects/ledger-wallet/ledger/.aigile/review-patches/critique-81f0815e74928c2ab114dd33b20c582f9e38ed08.md. A critique outside a burst cannot be recorded as a round.


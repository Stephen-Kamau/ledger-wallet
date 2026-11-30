#!/usr/bin/env bash
# Live e2e for freeze-v4: boot ledgerd on a real migrated DB and prove the freeze
# path end to end through HTTP. Unit tests ran against fakes and against the
# adapter; this is the wired path.
set -uo pipefail
ROOT="$1"; DB="$2"; PORT="$3"
cd "$ROOT" || exit 1
# One private directory, mode 0700, for everything this run writes to /tmp: the
# binary AND the response body. mktemp -d WITHOUT -u, because -u only reserves a name
# and deletes it, so anything could take the path between the reserve and the write.
#
# The body belongs here for the same reason the binary does, and fixing only the
# binary was the half-fix the reviewer caught (F1). A fixed /tmp/e2e.body is two
# defects: curl -o follows a symlink an attacker pre-created at that path, and two
# concurrent runs of this harness overwrite each other's responses, so every check
# reads whichever run wrote last. A per-run directory closes both.
WORK="$(mktemp -d /tmp/ledgerd-e2e-XXXXXX)" || exit 1
BIN="$WORK/ledgerd"
BODY="$WORK/body"
# The -wal and -shm siblings are the database too; removing only "$DB" left them
# behind in /tmp after every run.
cleanup() { rm -f "$BIN" "$BODY" "$DB" "$DB-wal" "$DB-shm"; rmdir "$WORK" 2>/dev/null; }
trap cleanup EXIT
go build -o "$BIN" ./cmd/ledgerd || exit 1
"$BIN" -db "$DB" -addr "127.0.0.1:$PORT" -admins=bank &
SRV=$!
trap 'kill $SRV 2>/dev/null; cleanup' EXIT
for i in $(seq 1 50); do
  curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
B="http://127.0.0.1:$PORT"
req() { # method path token body [idempotency-key]
  local m="$1" p="$2" t="$3" b="${4:-}" k="${5:-}"
  local -a h=(-H "Authorization: Bearer $t")
  [ -n "$k" ] && h+=(-H "Idempotency-Key: $k")
  if [ -n "$b" ]; then
    curl -sS -o "$BODY" -w '%{http_code}' -X "$m" "$B$p" "${h[@]}" -H 'Content-Type: application/json' -d "$b"
  else
    curl -sS -o "$BODY" -w '%{http_code}' -X "$m" "$B$p" "${h[@]}"
  fi
}
fail=0
check() { # label expected actual
  if [ "$2" = "$3" ]; then echo "PASS  $1 ($3)"; else echo "FAIL  $1: expected $2 got $3 :: $(head -c 200 "$BODY")"; fail=1; fi
}
code=$(req POST /accounts bank '{"currency":"USD","allow_negative":true}'); MINT=$(python3 -c "import json;print(json.load(open('$BODY'))['id'])" 2>/dev/null)
check "create mint account" 201 "$code"
code=$(req POST /accounts alice '{"currency":"USD"}'); ALICE=$(python3 -c "import json;print(json.load(open('$BODY'))['id'])" 2>/dev/null)
check "create alice" 201 "$code"
code=$(req POST /accounts bob '{"currency":"USD"}'); BOB=$(python3 -c "import json;print(json.load(open('$BODY'))['id'])" 2>/dev/null)
check "create bob" 201 "$code"
code=$(req POST /transfers bank "{\"from\":\"$MINT\",\"to\":\"$ALICE\",\"amount\":10000,\"currency\":\"USD\"}" mint-1)
check "mint to alice" 201 "$code"
code=$(req GET "/accounts/$ALICE" alice); SR=$(python3 -c "import json;print(json.load(open('$BODY')).get('status'))" 2>/dev/null)
check "alice readable" 200 "$code"
check "status on SINGLE read is active" "active" "$SR"
req GET /accounts alice >/dev/null; STATUS=$(python3 -c "import json,sys;d=json.load(open('$BODY'));print(next((a['status'] for a in d['accounts'] if a['id']=='$ALICE'),None))" 2>/dev/null)
check "alice status in LIST is active" "active" "$STATUS"
# F1 (Critical, Zola): the owner must NOT be able to freeze or unfreeze their own
# account - a control the controlled party can lift is no control. The first version of
# this harness called freeze only as the admin, which is why it passed while the hole
# was open. The negative case is the assertion that matters.
code=$(req POST "/accounts/$ALICE/freeze" alice)
check "OWNER cannot freeze her own account" 403 "$code"
code=$(req DELETE "/accounts/$ALICE/freeze" alice)
check "OWNER cannot unfreeze her own account" 403 "$code"
code=$(req POST "/accounts/$ALICE/freeze" bob)
check "STRANGER cannot freeze another account" 403 "$code"
code=$(req POST "/accounts/$ALICE/freeze" bank)
check "freeze alice (admin)" 200 "$code"
code=$(req GET "/accounts/$ALICE" alice); SR=$(python3 -c "import json;print(json.load(open('$BODY')).get('status'))" 2>/dev/null)
check "frozen alice STILL READABLE" 200 "$code"
check "status on SINGLE read is frozen" "frozen" "$SR"
req GET /accounts alice >/dev/null; STATUS=$(python3 -c "import json,sys;d=json.load(open('$BODY'));print(next((a['status'] for a in d['accounts'] if a['id']=='$ALICE'),None))" 2>/dev/null)
check "status in LIST now frozen" "frozen" "$STATUS"
code=$(req POST /transfers alice "{\"from\":\"$ALICE\",\"to\":\"$BOB\",\"amount\":100,\"currency\":\"USD\"}" frozen-out)
check "frozen account refused as FROM leg" 409 "$code"
CODE409=$(python3 -c "import json;d=json.load(open('$BODY'));print(d.get('error',{}).get('code') or d.get('code'))" 2>/dev/null)
check "refusal carries account_frozen" "account_frozen" "$CODE409"
code=$(req POST /transfers bank "{\"from\":\"$MINT\",\"to\":\"$ALICE\",\"amount\":100,\"currency\":\"USD\"}" frozen-in)
check "frozen account refused as TO leg" 409 "$code"
code=$(req POST "/accounts/$ALICE/holds" alice "{\"amount\":50,\"currency\":\"USD\"}" hold-frozen-1)
check "hold on frozen account refused" 409 "$code"
code=$(req DELETE "/accounts/$ALICE/freeze" bank)
check "unfreeze alice" 200 "$code"
code=$(req POST /transfers alice "{\"from\":\"$ALICE\",\"to\":\"$BOB\",\"amount\":100,\"currency\":\"USD\"}" after-thaw)
check "transfer works again after unfreeze" 201 "$code"
code=$(req POST /transfers alice "{\"from\":\"$ALICE\",\"to\":\"$BOB\",\"amount\":100,\"currency\":\"USD\"}" after-thaw)
check "C-3 replay returns the original as 200, not 500" 200 "$code"
code=$(req GET "/accounts/$BOB" bob); BAL=$(python3 -c "import json;print(json.load(open('$BODY'))['amount'])" 2>/dev/null)
check "replay posted once (bob=100)" "100" "$BAL"
echo "---"; [ "$fail" = 0 ] && echo "E2E PASS" || echo "E2E FAIL"
exit $fail

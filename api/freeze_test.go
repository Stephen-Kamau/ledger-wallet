package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Stephen-Kamau/ledger-wallet/core"
)

// This file is a mid-burst scope addition, like api/errors.go before it: Zola's
// adversarial review found a Critical (freeze/unfreeze gated owner-or-admin via
// isAllowedReader, when core/ledger.go:78 and tests/freeze_test.go both require
// admin-only - "an owner who could unfreeze their own account would make the
// control worthless") and zero API-level test coverage for freeze/unfreeze,
// which is why nothing caught it. This file closes the coverage gap the finding
// named; api/handlers.go closes the gate itself.
//
// Non-admin callers - owner and stranger alike - get the identical 403
// forbidden_admin_required: freeze is an ADMIN privilege gate (the same shape as
// createAccount's allow_negative gate, 10-api.md §2.4), not an ownership
// question, so it follows the mutation-endpoint idiom (Transfer/PlaceHold/
// ReleaseHold: 403 for a real-but-unauthorized account, 404 only for a genuinely
// unknown one) rather than the read-endpoint D-D1 idiom (404 for everything a
// non-owner touches). An unknown account id still 404s before the admin gate is
// even reached, for every caller including an admin - unchanged from before.
//
// --- freeze-capable test store ---------------------------------------------------
//
// fakes_test.go's memStore/memTx (outside this claim) predate freeze and do not
// implement core.AccountStatusWriter/AccountStatusReader, so core.setStatus
// returns ErrFreezeUnsupported against plain realHandler(). Rather than edit
// fakes_test.go, freezeStore wraps it: Store-level reads and the Tx the real
// InTx hands out are both decorated to merge in a status tracked in a side map,
// and the Tx is additionally given SetAccountStatus/AccountStatus. Nothing in
// fakes_test.go or api_test.go changes.

// freezeStore adds account-status persistence on top of an embedded *memStore.
type freezeStore struct {
	*memStore
	statuses map[core.AccountID]core.AccountStatus
}

func newFreezeStore() *freezeStore {
	return &freezeStore{memStore: newMemStore(), statuses: map[core.AccountID]core.AccountStatus{}}
}

// GetAccount overrides the embedded Store-level read to merge in the tracked
// status, so a non-transactional read (getBalance, getAvailable, the handlers'
// post-freeze re-read) sees it too.
func (s *freezeStore) GetAccount(ctx context.Context, id core.AccountID) (core.Account, error) {
	a, err := s.memStore.GetAccount(ctx, id)
	if err != nil {
		return a, err
	}
	if st, ok := s.statuses[id]; ok {
		a.Status = st
	}
	return a, nil
}

// InTx wraps the real Tx the embedded memStore hands out in freezeCapableTx, so
// core's setStatus (which type-asserts the Tx for AccountStatusWriter) finds the
// capability.
func (s *freezeStore) InTx(ctx context.Context, fn func(tx core.Tx) error) error {
	return s.memStore.InTx(ctx, func(tx core.Tx) error {
		return fn(freezeCapableTx{Tx: tx, statuses: s.statuses})
	})
}

// freezeCapableTx decorates a core.Tx with the status read/write capability and a
// GetAccount override that merges the tracked status in, the Tx-level twin of
// freezeStore.GetAccount above.
type freezeCapableTx struct {
	core.Tx
	statuses map[core.AccountID]core.AccountStatus
}

func (t freezeCapableTx) GetAccount(id core.AccountID) (core.Account, error) {
	a, err := t.Tx.GetAccount(id)
	if err != nil {
		return a, err
	}
	if st, ok := t.statuses[id]; ok {
		a.Status = st
	}
	return a, nil
}

func (t freezeCapableTx) SetAccountStatus(id core.AccountID, status core.AccountStatus) error {
	t.statuses[id] = status
	return nil
}

func (t freezeCapableTx) AccountStatus(id core.AccountID) (core.AccountStatus, error) {
	if st, ok := t.statuses[id]; ok {
		return st, nil
	}
	return core.AccountActive, nil
}

// freezeHandler builds a Handler over the real core engine on a freeze-capable
// store - realHandler's equivalent for tests that need an actual freeze to stick.
func freezeHandler(opts ...Option) *Handler {
	return NewHandler(core.New(newFreezeStore()), opts...)
}

// --- tests ------------------------------------------------------------------------

// TestFreeze_Admin_200 proves the happy path still works for the only principal
// now allowed to use it.
func TestFreeze_Admin_200(t *testing.T) {
	h := freezeHandler(WithAdmins("bank"))
	id := mustCreate(t, h, "alice", "USD")

	rec := do(t, h, http.MethodPost, "/accounts/"+id+"/freeze", "bank", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin freeze: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp accountResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Status != "frozen" {
		t.Fatalf("want status frozen, got %q", resp.Status)
	}
}

// TestFreeze_Owner_403 is the regression test for Zola's finding: the account
// owner, who is NOT an admin, must not be able to freeze their own account.
func TestFreeze_Owner_403(t *testing.T) {
	h := freezeHandler(WithAdmins("bank"))
	id := mustCreate(t, h, "alice", "USD")

	rec := do(t, h, http.MethodPost, "/accounts/"+id+"/freeze", "alice", nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("owner freeze: want 403, got %d (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErr(t, rec).Code; code != "forbidden_admin_required" {
		t.Fatalf("want forbidden_admin_required, got %q", code)
	}

	// The account must be provably untouched: still active.
	bal := do(t, h, http.MethodGet, "/accounts/"+id, "alice", nil, nil)
	var b balanceResp
	if err := json.Unmarshal(bal.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode balance: %v", err)
	}
	if b.Status != "active" {
		t.Fatalf("account must still be active after a refused owner freeze, got %q", b.Status)
	}
}

// TestUnfreeze_Owner_403 proves the owner cannot undo an admin's freeze either -
// the exact sentence core/ledger.go:78 is written against.
func TestUnfreeze_Owner_403(t *testing.T) {
	h := freezeHandler(WithAdmins("bank"))
	id := mustCreate(t, h, "alice", "USD")

	if rec := do(t, h, http.MethodPost, "/accounts/"+id+"/freeze", "bank", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("admin freeze setup: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	rec := do(t, h, http.MethodDelete, "/accounts/"+id+"/freeze", "alice", nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("owner unfreeze: want 403, got %d (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErr(t, rec).Code; code != "forbidden_admin_required" {
		t.Fatalf("want forbidden_admin_required, got %q", code)
	}

	bal := do(t, h, http.MethodGet, "/accounts/"+id, "bank", nil, nil)
	var b balanceResp
	if err := json.Unmarshal(bal.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode balance: %v", err)
	}
	if b.Status != "frozen" {
		t.Fatalf("account must still be frozen after a refused owner unfreeze, got %q", b.Status)
	}
}

// TestFreeze_Stranger_403 proves a non-owner, non-admin principal gets the exact
// same answer as the owner does - freeze is an admin gate, not an ownership one,
// so there is no owner-vs-stranger distinction to leak. Plain realHandler is
// enough here: the request is refused before core.FreezeAccount is ever called.
func TestFreeze_Stranger_403(t *testing.T) {
	h, _ := realHandler(WithAdmins("bank"))
	id := mustCreate(t, h, "alice", "USD")

	rec := do(t, h, http.MethodPost, "/accounts/"+id+"/freeze", "mallory", nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stranger freeze: want 403, got %d (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErr(t, rec).Code; code != "forbidden_admin_required" {
		t.Fatalf("want forbidden_admin_required, got %q", code)
	}
}

// TestFreeze_UnknownAccount_404 proves the not-found behaviour for a genuinely
// unknown account id is unchanged - including for an admin, since the admin gate
// must not run before the existence check. Plain realHandler: the request never
// reaches core.FreezeAccount.
func TestFreeze_UnknownAccount_404(t *testing.T) {
	h, _ := realHandler(WithAdmins("bank"))

	rec := do(t, h, http.MethodPost, "/accounts/does-not-exist/freeze", "bank", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown account freeze: want 404, got %d (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErr(t, rec).Code; code != "account_not_found" {
		t.Fatalf("want account_not_found, got %q", code)
	}
}

// TestUnfreeze_UnknownAccount_404 is the DELETE-side twin of the above.
func TestUnfreeze_UnknownAccount_404(t *testing.T) {
	h, _ := realHandler(WithAdmins("bank"))

	rec := do(t, h, http.MethodDelete, "/accounts/does-not-exist/freeze", "bank", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown account unfreeze: want 404, got %d (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErr(t, rec).Code; code != "account_not_found" {
		t.Fatalf("want account_not_found, got %q", code)
	}
}

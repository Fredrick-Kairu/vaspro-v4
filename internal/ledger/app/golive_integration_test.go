//go:build integration

package app_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

// TestHasLiveTopup: the go-live checklist's "first top-up" (task 8.5,
// OQ-42) is a live main-wallet credit from a real rail. A sandbox top-up
// never counts; a staff dev top-up counts only where dev top-ups are on.
func TestHasLiveTopup(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	post := func(tenant uuid.UUID, from, to domain.AccountKey, amount int64) {
		t.Helper()
		ref := uuid.New()
		if _, err := h.svc.Post(ctx, app.PostRequest{
			TenantID: &tenant, IdempotencyKey: "topup:" + ref.String(), Type: domain.TxnTopup, Description: "top-up",
			ReferenceType: "collection_notice", ReferenceID: &ref,
			Lines: []domain.Line{{Account: from, Direction: domain.Debit, AmountMinor: amount}, {Account: to, Direction: domain.Credit, AmountMinor: amount}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	has := func(svc *app.Service, tenant uuid.UUID) bool {
		t.Helper()
		ok, err := svc.HasLiveTopup(ctx, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	mpesa := domain.AccountKey{Type: domain.ProviderClearing, Rail: "mpesa_ke", Currency: "KES"}
	devRail := domain.AccountKey{Type: domain.ProviderClearing, Rail: "sandbox", Currency: "KES"}
	main := domain.AccountKey{Type: domain.MainWallet, Currency: "KES"}

	fresh := uuid.New()
	if has(h.svc, fresh) {
		t.Fatal("an account with nothing has a top-up")
	}

	sandboxOnly := uuid.New()
	post(sandboxOnly, domain.AccountKey{Type: domain.ProviderClearing, Rail: "sandbox", Currency: domain.SandboxCurrency},
		domain.AccountKey{Type: domain.MainWallet, Currency: domain.SandboxCurrency}, 10000)
	if has(h.svc, sandboxOnly) || has(h.service(t, true), sandboxOnly) {
		t.Fatal("a sandbox top-up counts, with dev top-ups off or on")
	}

	dev := uuid.New()
	post(dev, devRail, main, 500000)
	if has(h.service(t, false), dev) {
		t.Fatal("a dev top-up counts where dev top-ups are off")
	}
	if !has(h.service(t, true), dev) {
		t.Fatal("a dev top-up doesn't count where dev top-ups are on")
	}

	paid := uuid.New()
	post(paid, mpesa, main, 150000)
	if !has(h.service(t, false), paid) {
		t.Fatal("an M-Pesa top-up doesn't count")
	}

	matched := uuid.New()
	suspense := domain.AccountKey{Type: domain.Suspense, Currency: "KES"}
	ref := uuid.New()
	if _, err := h.svc.Post(ctx, app.PostRequest{
		IdempotencyKey: "suspense:" + ref.String(), Type: domain.TxnTopup, Description: "unmatched", ReferenceType: "collection_notice", ReferenceID: &ref,
		Lines: []domain.Line{{Account: mpesa, Direction: domain.Debit, AmountMinor: 50000}, {Account: suspense, Direction: domain.Credit, AmountMinor: 50000}},
	}); err != nil {
		t.Fatal(err)
	}
	post(matched, suspense, main, 50000)
	if !has(h.service(t, false), matched) {
		t.Fatal("a paybill payment matched out of suspense doesn't count")
	}
	if has(h.service(t, false), fresh) {
		t.Fatal("another account's top-ups count")
	}
}

//go:build integration

package app_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
)

// Sandbox wallets (task 8.2b, data model §12, OQ-35/OQ-36): XTS money
// credited each month, sandbox tokens bought with it at the account's
// own (KES) price, an auto-buy rule from the start, usage settled with
// no VAT.

var (
	mainXTS    = domain.AccountKey{Type: domain.MainWallet, Currency: "XTS"}
	smsXTS     = domain.AccountKey{Type: domain.ServiceWallet, ServiceCode: "sms", Currency: "XTS"}
	revenueXTS = domain.AccountKey{Type: domain.Revenue, ServiceCode: "sms", Currency: "XTS"}
	issuance   = domain.AccountKey{Type: domain.SandboxIssuance, Currency: "XTS"}
)

func sandboxHold(tenant uuid.UUID, tokens string) app.HoldRequest {
	r := holdReq(tenant, tokens)
	r.Account = smsXTS
	r.ReferenceType = "message"
	r.ExpiresAt = testNow.AddDate(1, 0, 0) // these tests move the clock months on
	return r
}

func sandboxCredits(t testing.TB, h harness, tenant uuid.UUID) []string {
	t.Helper()
	rows, err := h.super.Query(context.Background(),
		`SELECT month || ':' || amount_minor FROM sandbox_credits WHERE tenant_id = $1 ORDER BY month`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func creditPostings(t testing.TB, h harness, tenant uuid.UUID) int {
	t.Helper()
	var n int
	if err := h.super.QueryRow(context.Background(),
		`SELECT count(*) FROM transactions WHERE tenant_id = $1 AND type = 'sandbox_credit'`, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSandbox_FirstHoldCreditsAndAutoBuys(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()

	res, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1"))
	if err != nil {
		t.Fatalf("a first sandbox send's hold: %v", err)
	}

	t.Run("the month's credit", func(t *testing.T) {
		if got := sandboxCredits(t, h, tenant); len(got) != 1 || got[0] != "2026-11:100000" {
			t.Fatalf("credits %v", got)
		}
		if creditPostings(t, h, tenant) != 1 {
			t.Fatal("not one credit posting")
		}
		// 1,000.00 credited, then 1,000 tokens bought at the KES list
		// price mirrored (0.80): 800.00.
		if b := balanceOf(t, h, tenant, mainXTS); b.BalanceMinor != 20000 {
			t.Fatalf("sandbox main wallet %d, want 20000", b.BalanceMinor)
		}
		if got := systemBalance(t, h, issuance); got != 100000 {
			t.Fatalf("sandbox issuance %d", got)
		}
	})
	t.Run("the starting auto-buy rule bought the tokens, and the hold says so", func(t *testing.T) {
		rules, err := h.svc.ListAutoBuyRules(ctx, tenant)
		if err != nil || len(rules) != 1 {
			t.Fatalf("rules %+v, %v", rules, err)
		}
		if r := rules[0]; r.ServiceCode != "sms" || r.Currency != "XTS" || !r.BelowTokens.Equal(tok("100")) || !r.BuyTokens.Equal(tok("1000")) || !r.Enabled {
			t.Fatalf("rule %+v", r)
		}
		if res.AutoBuy == nil || !res.AutoBuy.Tokens.Equal(tok("1000")) || res.AutoBuy.CostMinor != 80000 || res.AutoBuy.LotID == uuid.Nil {
			t.Fatalf("the hold's auto-buy %+v", res.AutoBuy)
		}
		b := balanceOf(t, h, tenant, smsXTS)
		if !b.TokensRemaining.Equal(tok("1000")) || !b.HeldTokens.Equal(tok("1")) || b.BalanceMinor != 80000 {
			t.Fatalf("sandbox SMS wallet %+v", b)
		}
	})
	t.Run("a replayed hold reports no new purchase", func(t *testing.T) {
		again, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1"))
		if err != nil {
			t.Fatal(err)
		}
		if again.AutoBuy != nil && !again.Replayed {
			t.Fatalf("a second hold bought again: %+v", again.AutoBuy)
		}
	})
	t.Run("a second hold this month credits nothing more", func(t *testing.T) {
		if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "5")); err != nil {
			t.Fatal(err)
		}
		if creditPostings(t, h, tenant) != 1 || len(sandboxCredits(t, h, tenant)) != 1 {
			t.Fatal("credited twice in a month")
		}
	})
	t.Run("its client events say sandbox", func(t *testing.T) { // task 8.2d
		rows, err := h.super.Query(ctx, `SELECT event_type, payload->'data'->>'environment' FROM outbox_events WHERE tenant_id = $1`, tenant)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var typ string
			var environment *string
			if err := rows.Scan(&typ, &environment); err != nil {
				t.Fatal(err)
			}
			seen[typ] = true
			if environment == nil || *environment != "sandbox" {
				t.Errorf("%s says %v", typ, environment)
			}
		}
		if !seen["tokens.purchased"] || !seen["autobuy.triggered"] {
			t.Fatalf("events %v", seen)
		}
	})
	t.Run("live money untouched: no KES wallet or rule", func(t *testing.T) {
		bals, err := h.svc.GetBalances(ctx, &tenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range bals {
			if b.Account.Currency != "XTS" {
				t.Errorf("a sandbox hold opened %+v", b.Account)
			}
		}
	})
}

func TestSandbox_MonthlyCredit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()

	// 20:59:59 UTC on 30 Nov is still November in Nairobi.
	h.clk.Set(time.Date(2026, 11, 30, 20, 59, 59, 0, time.UTC))
	if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1")); err != nil {
		t.Fatal(err)
	}
	// Spend down: buy more so the wallet holds less than the level.
	p := purchase(tenant, "sms", "XTS", "100")
	if _, err := h.svc.PurchaseTokens(ctx, p); err != nil {
		t.Fatal(err)
	}
	if b := balanceOf(t, h, tenant, mainXTS); b.BalanceMinor != 12000 {
		t.Fatalf("after spending %d, want 12000", b.BalanceMinor)
	}
	// 21:00 UTC is 1 December in Nairobi: topped up to the level, by
	// 88,000, not by another 100,000.
	h.clk.Set(time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC))
	if _, err := h.svc.PurchaseTokens(ctx, purchase(tenant, "sms", "XTS", "10")); err != nil {
		t.Fatal(err)
	}
	if got := sandboxCredits(t, h, tenant); len(got) != 2 || got[1] != "2026-12:88000" {
		t.Fatalf("credits %v", got)
	}
	if b := balanceOf(t, h, tenant, mainXTS); b.BalanceMinor != 100000-800 {
		t.Fatalf("after December's credit and a purchase of 10: %d", b.BalanceMinor)
	}
	// A wallet at or above the level: the month is marked, nothing posted.
	h.clk.Set(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, err := h.svc.Post(ctx, post(tenant, domain.TxnTopup, d(domain.AccountKey{Type: domain.ProviderClearing, Rail: "sandbox", Currency: "XTS"}, 50000), c(mainXTS, 50000))); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1")); err != nil {
		t.Fatal(err)
	}
	if got := sandboxCredits(t, h, tenant); len(got) != 3 || got[2] != "2027-01:0" {
		t.Fatalf("credits %v", got)
	}
	if creditPostings(t, h, tenant) != 2 {
		t.Fatal("a posting for a wallet already at the level")
	}
}

func TestSandbox_ConcurrentFirstRequests(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()
	warmPool(t, h.app, 20)

	// burst releases n first-of-month holds together; none may fail.
	burst := func(t *testing.T, n int) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, n)
		start := make(chan struct{})
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1"))
				errs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("a first-of-month request failed: %v", err)
			}
		}
	}

	t.Run("the first month, as the wallet opens", func(t *testing.T) {
		burst(t, 20)
		if creditPostings(t, h, tenant) != 1 || len(sandboxCredits(t, h, tenant)) != 1 {
			t.Fatalf("%d credit postings, credits %v", creditPostings(t, h, tenant), sandboxCredits(t, h, tenant))
		}
		if b := balanceOf(t, h, tenant, smsXTS); !b.HeldTokens.Equal(tok("20")) {
			t.Fatalf("held %s", b.HeldTokens)
		}
	})
	// The wallet exists now, so only the credit's own serialisation keeps
	// a later month to one posting.
	t.Run("a later month, the wallet already open", func(t *testing.T) {
		h.clk.Set(time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC))
		burst(t, 20)
		if got := sandboxCredits(t, h, tenant); creditPostings(t, h, tenant) != 2 || len(got) != 2 || got[1] != "2026-12:80000" {
			t.Fatalf("%d credit postings, credits %v", creditPostings(t, h, tenant), got)
		}
	})
}

func TestSandbox_BalanceRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	user, tenant := uuid.New(), uuid.New()
	h.access.Grant(user, tenant, app.PermBillingRead)

	t.Run("an account that never used the sandbox gets nothing", func(t *testing.T) {
		v, err := h.svc.TenantBalances(ctx, user, tenant)
		if err != nil || len(v.Balances) != 0 || v.SandboxCreditResetsAt != nil {
			t.Fatalf("%+v, %v", v, err)
		}
		if len(sandboxCredits(t, h, tenant)) != 0 {
			t.Fatal("a balance read credited an account with no sandbox wallet")
		}
	})
	if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1")); err != nil {
		t.Fatal(err)
	}
	t.Run("the next month's first read tops up and says when it resets", func(t *testing.T) {
		h.clk.Set(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
		v, err := h.svc.TenantBalances(ctx, user, tenant)
		if err != nil {
			t.Fatal(err)
		}
		if got := sandboxCredits(t, h, tenant); len(got) != 2 || got[1] != "2026-12:80000" {
			t.Fatalf("credits %v", got)
		}
		want := time.Date(2027, 1, 1, 0, 0, 0, 0, nairobi(t))
		if v.SandboxCreditResetsAt == nil || !v.SandboxCreditResetsAt.Equal(want) {
			t.Fatalf("resets %v, want %v", v.SandboxCreditResetsAt, want)
		}
	})
	t.Run("a read never fails because of the top-up; the next hold does it", func(t *testing.T) {
		h.clk.Set(time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC))
		failing := app.New(app.Deps{Pool: h.app, Clock: h.clk, Identity: h.staff, Accounts: describeDown{h.access}, Packs: testPacks(t), Sandboxes: testSandboxes(t)})
		v, err := failing.TenantBalances(ctx, user, tenant)
		if err != nil {
			t.Fatalf("the read failed with the top-up: %v", err)
		}
		if len(v.Balances) == 0 {
			t.Fatal("no balances")
		}
		if len(sandboxCredits(t, h, tenant)) != 2 {
			t.Fatal("credited without the account's zone")
		}
		if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1")); err != nil {
			t.Fatal(err)
		}
		if len(sandboxCredits(t, h, tenant)) != 3 {
			t.Fatal("the next hold didn't top up")
		}
	})
}

// describeDown is accounts answering access checks but not describing
// accounts.
type describeDown struct{ adapters.Accounts }

func (describeDown) DescribeTenant(context.Context, uuid.UUID) (adapters.TenantProfile, error) {
	return adapters.TenantProfile{}, context.DeadlineExceeded
}

func TestSandbox_PricesMirrorTheAccountsCurrency(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()
	// The tenant's KES deal (0.50) applies to its sandbox purchases too.
	seedPrice(t, h, &tenant, "sms", "KES", "0", "50", jan1, nil)
	if _, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1")); err != nil {
		t.Fatal(err)
	}
	if b := balanceOf(t, h, tenant, mainXTS); b.BalanceMinor != 100000-50000 {
		t.Fatalf("1,000 tokens at the deal: main %d, want 50000", b.BalanceMinor)
	}
	t.Run("an account in another currency mirrors that one", func(t *testing.T) {
		ug := uuid.New()
		h.access.SetProfile(ug, adapters.TenantProfile{CountryCode: "UG", Currency: "UGX", TimeZone: "Africa/Kampala"})
		_, err := h.svc.PlaceHold(ctx, sandboxHold(ug, "1"))
		wantErr(t, err, app.ErrValidation) // no sandbox file for UG
		if len(sandboxCredits(t, h, ug)) != 0 {
			t.Fatal("credited a country with no sandbox")
		}
	})
}

func TestSandbox_SettlementHasNoVAT(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()
	req := sandboxHold(tenant, "400")
	if _, err := h.svc.PlaceHold(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.CaptureHold(ctx, capture(tenant, req, "380")); err != nil {
		t.Fatal(err)
	}
	_, end := domain.WindowFor(h.clk.Now().Add(10*time.Minute), app.DefaultSettlementWindow)
	if _, err := h.svc.SettleUsage(ctx, end); err != nil {
		t.Fatal(err)
	}
	// 380 tokens at 0.80: 304.00, all revenue, no VAT line anywhere.
	if got := systemBalance(t, h, revenueXTS); got != 30400 {
		t.Fatalf("sandbox revenue %d, want 30400", got)
	}
	var vatLines int
	if err := h.super.QueryRow(ctx, `SELECT count(*) FROM entries e JOIN accounts a ON a.id = e.account_id WHERE a.type = 'tax_payable' AND e.currency = 'XTS'`).Scan(&vatLines); err != nil {
		t.Fatal(err)
	}
	if vatLines != 0 {
		t.Fatalf("%d sandbox VAT lines", vatLines)
	}
}

func TestSandbox_ADevelopersRuleIsKept(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()
	if _, err := h.svc.SetAutoBuyRule(ctx, tenant, app.AutoBuyRule{ServiceCode: "sms", Currency: "XTS", BelowTokens: tok("10"), BuyTokens: tok("50"), Enabled: false}); err != nil {
		t.Fatal(err)
	}
	_, err := h.svc.PlaceHold(ctx, sandboxHold(tenant, "1"))
	wantErr(t, err, app.ErrInsufficientTokens) // their rule is off: BAL-4002
	rules, err := h.svc.ListAutoBuyRules(ctx, tenant)
	if err != nil || len(rules) != 1 || rules[0].Enabled || !rules[0].BuyTokens.Equal(tok("50")) {
		t.Fatalf("the developer's rule was replaced: %+v, %v", rules, err)
	}
	if b := balanceOf(t, h, tenant, mainXTS); b.BalanceMinor != 100000 {
		t.Fatalf("the credit still arrives: %d", b.BalanceMinor)
	}
}

func TestSandbox_LiveHoldsTouchNoSandbox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant := uuid.New()
	fundSMS(t, h, tenant, 10)
	if _, err := h.svc.PlaceHold(ctx, holdReq(tenant, "1")); err != nil {
		t.Fatal(err)
	}
	if len(sandboxCredits(t, h, tenant)) != 0 {
		t.Fatal("a live hold credited the sandbox")
	}
	if rules, _ := h.svc.ListAutoBuyRules(ctx, tenant); len(rules) != 0 {
		t.Fatalf("a live account got a rule: %+v", rules)
	}
}

func nairobi(t testing.TB) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

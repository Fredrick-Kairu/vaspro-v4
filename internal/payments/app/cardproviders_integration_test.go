//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/dpo"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/paystack"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/pesapal"
)

// Made-up test credentials for the providers' wire fakes; nothing real.
const (
	psSecret    = "sk_test_fake_paystack_secret_9b2" //nolint:gosec // G101: a made-up test key; gitleaks:allow
	ppKey       = "fake-pesapal-consumer-key-9b2"    //nolint:gosec // G101: a made-up test key; gitleaks:allow
	ppSecret    = "fake-pesapal-consumer-secret-9b2" //nolint:gosec // G101: a made-up test secret; gitleaks:allow
	dpoCompany  = "FAKE-DPO-COMPANY-TOKEN-9B2"       //nolint:gosec // G101: a made-up test token; gitleaks:allow
	dpoService  = "5525"
	opsEmail    = "ops@example.test"
	publicCards = "https://payments.example.test"
)

// lateCards is the adapters' credential source, set once the harness
// (which makes the real one) exists.
type lateCards struct{ src adapters.CardCredentialSource }

func (l *lateCards) CardCredentials(ctx context.Context, rail string, account uuid.UUID) (adapters.CardCredentials, error) {
	return l.src.CardCredentials(ctx, rail, account)
}

type providerHarness struct {
	*stkHarness
	ps  *paystack.Fake
	pp  *pesapal.Fake
	dpo *dpo.Fake
}

// newProviderHarness runs payments with the three real adapters against
// their wire fakes, their credentials read from the database as in
// production.
func newProviderHarness(t *testing.T) *providerHarness {
	t.Helper()
	ph := &providerHarness{ps: paystack.New(psSecret), pp: pesapal.New(ppKey, ppSecret), dpo: dpo.New(dpoCompany, dpoService)}
	t.Cleanup(ph.ps.Close)
	t.Cleanup(ph.pp.Close)
	t.Cleanup(ph.dpo.Close)
	late := &lateCards{}
	sh := newSTKHarness(t, func(d *app.Deps) {
		d.CardProviders = map[string]adapters.CardProvider{
			"paystack": adapters.NewPaystack(adapters.CardConfig{BaseURL: ph.ps.URL(), Rail: "card_paystack", Credentials: late}),
			"pesapal":  adapters.NewPesapal(adapters.CardConfig{BaseURL: ph.pp.URL(), Rail: "card_pesapal", Credentials: late}),
			"dpo":      adapters.NewDPO(adapters.CardConfig{BaseURL: ph.dpo.URL(), Rail: "card_dpo", Credentials: late}),
		}
		d.LiveCardProvider = "paystack"
		d.CallbackBaseURL = publicCards
	})
	late.src = sh.creds
	ph.stkHarness = sh
	sh.staff.Add(opsEmail)
	if err := sh.svc.SyncRails(context.Background()); err != nil {
		t.Fatal(err)
	}
	return ph
}

// merchant adds a card rail's merchant account with its credentials.
func (ph *providerHarness) merchant(t *testing.T, rail string, creds map[string]string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	acct, err := ph.svc.AddRailAccount(ctx, app.AddRailAccountRequest{StaffEmail: opsEmail, RailCode: rail, Number: "M-" + rail, DisplayName: "VASPRO"})
	if err != nil || acct.AccountType != "merchant" || acct.Status != "pending_verification" {
		t.Fatalf("adding %s: %+v, %v", rail, acct, err)
	}
	for kind, v := range creds {
		if err := ph.svc.SetRailCredential(ctx, app.SetRailCredentialRequest{StaffEmail: opsEmail, RailAccountID: acct.ID, Kind: kind, Secret: []byte(v)}); err != nil {
			t.Fatalf("%s %s: %v", rail, kind, err)
		}
	}
	return acct.ID
}

// rate gives a provider a fee rate in the test's KE pack (finance
// hasn't supplied DPO's or Pesapal's).
func (ph *providerHarness) rate(code string, bps, fixed int64) {
	for i, p := range ph.ke.Cards.Providers {
		if p.Code == code {
			ph.ke.Cards.Providers[i].FeeBPS, ph.ke.Cards.Providers[i].FeeFixedMinor = &bps, &fixed
		}
	}
}

func (ph *providerHarness) status(t *testing.T, account uuid.UUID) string {
	t.Helper()
	var s string
	if err := ph.super.QueryRow(context.Background(), `SELECT status FROM rail_accounts WHERE id = $1`, account).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCardMerchantAccounts: the providers' merchant accounts set up by
// the ops path (task 9.7b-2): each provider's credential kinds, sealed;
// a harmless call with them before the account goes active; Pesapal's
// IPN registered and its ID stored with them.
func TestCardMerchantAccounts(t *testing.T) {
	ph := newProviderHarness(t)
	ctx := context.Background()

	t.Run("Paystack: its secret key, checked with Paystack", func(t *testing.T) {
		acct := ph.merchant(t, "card_paystack", map[string]string{"secret_key": "sk_test_wrong"}) //nolint:gosec // G101: made up; gitleaks:allow
		if err := ph.svc.SetRailCredential(ctx, app.SetRailCredentialRequest{StaffEmail: opsEmail, RailAccountID: acct, Kind: "app_key", Secret: []byte("x")}); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("a Daraja kind on a card account: %v", err)
		}
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); !errors.Is(err, app.ErrVerificationFailed) || ph.status(t, acct) != "pending_verification" {
			t.Fatalf("a wrong key: %v, %s", err, ph.status(t, acct))
		}
		if err := ph.svc.SetRailCredential(ctx, app.SetRailCredentialRequest{StaffEmail: opsEmail, RailAccountID: acct, Kind: "secret_key", Secret: []byte(psSecret)}); err != nil {
			t.Fatal(err)
		}
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); err != nil || ph.status(t, acct) != "active" {
			t.Fatalf("the key: %v, %s", err, ph.status(t, acct))
		}
		if err := ph.svc.RegisterCardNotifications(ctx, opsEmail, acct); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("Paystack needs no registration: %v", err)
		}
	})

	t.Run("Pesapal: its keys, then its IPN registered, then checked", func(t *testing.T) {
		acct := ph.merchant(t, "card_pesapal", map[string]string{"consumer_key": ppKey, "consumer_secret": ppSecret})
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("verified with no IPN: %v", err)
		}
		if err := ph.svc.SetRailCredential(ctx, app.SetRailCredentialRequest{StaffEmail: opsEmail, RailAccountID: acct, Kind: "ipn_id", Secret: []byte("typed")}); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("an IPN ID typed in: %v", err)
		}
		if err := ph.svc.RegisterCardNotifications(ctx, "someone@example.test", acct); !errors.Is(err, app.ErrNotStaff) {
			t.Fatalf("not staff: %v", err)
		}
		if err := ph.svc.RegisterCardNotifications(ctx, opsEmail, acct); err != nil {
			t.Fatal(err)
		}
		reg := ph.pp.Registered[len(ph.pp.Registered)-1]
		if reg["url"] != publicCards+"/v1/payments/callbacks/cards/pesapal/"+app.CardCallbackToken(callbackSecret, "pesapal") || reg["ipn_notification_type"] != "POST" {
			t.Fatalf("registered %v", reg)
		}
		var sealed []byte
		if err := ph.super.QueryRow(ctx, `SELECT ciphertext FROM rail_credentials WHERE rail_account_id = $1 AND kind = 'ipn_id' AND status = 'active'`, acct).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(sealed, []byte("ipn-")) {
			t.Fatal("the IPN ID is stored in the clear")
		}
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); err != nil || ph.status(t, acct) != "active" {
			t.Fatalf("verify: %v, %s", err, ph.status(t, acct))
		}
	})

	t.Run("DPO: its company token and service type", func(t *testing.T) {
		acct := ph.merchant(t, "card_dpo", map[string]string{"company_token": "WRONG", "service_type": dpoService})
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); !errors.Is(err, app.ErrVerificationFailed) {
			t.Fatalf("a wrong token: %v", err)
		}
		if err := ph.svc.SetRailCredential(ctx, app.SetRailCredentialRequest{StaffEmail: opsEmail, RailAccountID: acct, Kind: "company_token", Secret: []byte(dpoCompany)}); err != nil {
			t.Fatal(err)
		}
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, acct); err != nil || ph.status(t, acct) != "active" {
			t.Fatalf("verify: %v, %s", err, ph.status(t, acct))
		}
	})

	if logs := ph.logs.String(); strings.Contains(logs, psSecret) || strings.Contains(logs, ppSecret) || strings.Contains(logs, dpoCompany) {
		t.Fatal("a credential reached the logs")
	}
}

// TestCardProviders_ThroughPayments: each real adapter through payments
// end to end against its wire fake (task 9.7b-2): the payer's email
// sent; the notification checked, answered as the provider expects, and
// followed by asking the provider; the base amount credited once;
// Paystack's saved card charged by auto-pay with the email it was saved
// under.
func TestCardProviders_ThroughPayments(t *testing.T) {
	ph := newProviderHarness(t)
	ctx := context.Background()
	ph.merchant(t, "card_paystack", map[string]string{"secret_key": psSecret})
	pp := ph.merchant(t, "card_pesapal", map[string]string{"consumer_key": ppKey, "consumer_secret": ppSecret})
	ph.merchant(t, "card_dpo", map[string]string{"company_token": dpoCompany, "service_type": dpoService})
	if err := ph.svc.RegisterCardNotifications(ctx, opsEmail, pp); err != nil {
		t.Fatal(err)
	}
	for _, rail := range []string{"card_paystack", "card_pesapal", "card_dpo"} {
		var id uuid.UUID
		if err := ph.super.QueryRow(ctx, `SELECT id FROM rail_accounts WHERE rail_code = $1`, rail).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := ph.svc.VerifyRailAccount(ctx, opsEmail, id); err != nil {
			t.Fatalf("%s: %v", rail, err)
		}
	}
	user, tenant := ph.client()
	session := uuid.New()
	ph.staff.SetEmail(user, "ada@example.test")
	ph.staff.StepUp(user, session)
	callback := func(provider string, n adapters.CardNotification) adapters.CardAck {
		t.Helper()
		ack, err := ph.svc.HandleCardCallback(ctx, provider, app.CardCallbackToken(callbackSecret, provider), n)
		if err != nil {
			t.Fatalf("%s's notification: %v", provider, err)
		}
		return ack
	}

	t.Run("Paystack: paid with the card saved, then auto-pay charges it", func(t *testing.T) {
		ph.ps.PassFees(150) // Paystack adds its fee; VASPRO receives the base (OQ-51)
		top, err := ph.svc.StartCardTopup(ctx, user, session, tenant, "ps-1", 500000, true)
		if err != nil || !strings.HasPrefix(top.RedirectURL, "https://checkout.paystack.com/") {
			t.Fatalf("started %+v, %v", top, err)
		}
		in := ph.ps.Initialized[len(ph.ps.Initialized)-1]
		if in["email"] != "ada@example.test" || in["amount"] != float64(500000) || in["reference"] != top.ID.String() {
			t.Fatalf("initialize %v", in)
		}
		ph.ps.Pay(top.ID.String())
		forged := ph.ps.Webhook(top.ID.String())
		forged.Body = append(forged.Body[:len(forged.Body)-1], ' ', '}')
		if _, err := ph.svc.HandleCardCallback(ctx, "paystack", app.CardCallbackToken(callbackSecret, "paystack"), forged); !errors.Is(err, app.ErrBadCallback) {
			t.Fatalf("a forged notification: %v", err)
		}
		for range 2 {
			callback("paystack", ph.ps.Webhook(top.ID.String()))
		}
		if ph.ledger.Credited(tenant) != 500000 {
			t.Fatalf("credited %d", ph.ledger.Credited(tenant))
		}
		cards, err := ph.svc.ListCards(ctx, user, tenant)
		if err != nil || len(cards) != 1 || cards[0].Provider != "paystack" || cards[0].Last4 != "4081" || cards[0].Brand != "visa" {
			t.Fatalf("cards %+v, %v", cards, err)
		}
		env, _ := platformevents.New(uuid.New(), "card_charge.requested", 1, tenant, time.Now().UTC(), "", map[string]any{
			"tenant_id": tenant, "invoice_id": uuid.New(), "card_id": cards[0].ID, "amount_minor": 116000, "currency": "KES",
			"credits": "receivable", "number": "VKE-INV-000009"})
		raw, _ := json.Marshal(env)
		if err := ph.svc.HandleCardChargeRequested(ctx, raw); err != nil {
			t.Fatal(err)
		}
		ch := ph.ps.Charged[len(ph.ps.Charged)-1]
		if ch["email"] != "ada@example.test" || ch["amount"] != float64(116000) || !strings.HasPrefix(ch["authorization_code"].(string), "AUTH_") {
			t.Fatalf("charge %v", ch)
		}
		if ph.ledger.Receivable(tenant) != 116000 {
			t.Fatalf("receivable %d", ph.ledger.Receivable(tenant))
		}
	})

	t.Run("Pesapal: VASPRO's fee in the amount; its IPN answered as it expects", func(t *testing.T) {
		ph.svc.SetLiveCardProvider("pesapal")
		ph.rate("pesapal", 300, 0) // 3% of 2,500.50 is 75.02, rounded up
		before := ph.ledger.Credited(tenant)
		top, err := ph.svc.StartCardTopup(ctx, user, session, tenant, "pp-1", 250050, false)
		if err != nil || top.FeeMinor != 7502 {
			t.Fatalf("started %+v, %v", top, err)
		}
		sub := ph.pp.Submitted[len(ph.pp.Submitted)-1]
		if sub["amount"] != json.Number("2575.52") || sub["id"] != top.ID.String() {
			t.Fatalf("order %v", sub)
		}
		tracking := (&cardHarness{stkHarness: ph.stkHarness}).providerRef(t, top.ID)
		ack := callback("pesapal", ph.pp.Webhook(tracking)) // before paying: nothing applied
		if ack.ContentType != "application/json" || !strings.Contains(string(ack.Body), `"orderTrackingId":"`+tracking+`"`) {
			t.Fatalf("ack %s", ack.Body)
		}
		if ph.ledger.Credited(tenant) != before {
			t.Fatal("credited before paying")
		}
		ph.pp.Pay(tracking)
		callback("pesapal", ph.pp.Webhook(tracking))
		if ph.ledger.Credited(tenant)-before != 250050 {
			t.Fatalf("credited %d", ph.ledger.Credited(tenant)-before)
		}
		// Pesapal saves no cards: asking to save is refused, nothing started.
		if _, err := ph.svc.StartCardTopup(ctx, user, session, tenant, "pp-2", 100000, true); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("saving through Pesapal: %v", err)
		}
	})

	t.Run("DPO: VASPRO's fee in the final amount, the base credited", func(t *testing.T) {
		ph.svc.SetLiveCardProvider("dpo")
		ph.rate("dpo", 350, 1000)
		before := ph.ledger.Credited(tenant)
		top, err := ph.svc.StartCardTopup(ctx, user, session, tenant, "dpo-1", 100000, false)
		if err != nil || top.FeeMinor != 4500 || !strings.HasPrefix(top.RedirectURL, "https://secure.3gdirectpay.com/payv2.php?ID=") {
			t.Fatalf("started %+v, %v", top, err)
		}
		req := ph.dpo.Requests[len(ph.dpo.Requests)-1]
		if req.Transaction.PaymentAmount != "1045.00" || req.Transaction.CustomerEmail != "ada@example.test" || req.Transaction.CompanyRef != top.ID.String() {
			t.Fatalf("createToken %+v", req)
		}
		token := (&cardHarness{stkHarness: ph.stkHarness}).providerRef(t, top.ID)
		ph.dpo.Pay(token)
		if ack := callback("dpo", ph.dpo.Webhook(token)); !strings.Contains(string(ack.Body), "<Response>OK</Response>") {
			t.Fatalf("ack %s", ack.Body)
		}
		if got := ph.ledger.Credited(tenant) - before; got != 100000 {
			t.Fatalf("credited %d, want the base 100000", got)
		}
	})

	if logs := ph.logs.String(); strings.Contains(logs, psSecret) || strings.Contains(logs, ppSecret) || strings.Contains(logs, dpoCompany) ||
		strings.Contains(logs, "AUTH_") || strings.Contains(logs, "ada@example.test") {
		t.Fatal("a credential, a card token or the payer's email reached the logs")
	}
}

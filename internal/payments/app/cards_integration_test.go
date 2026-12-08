//go:build integration

package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/paylinks"
)

type cardHarness struct {
	*stkHarness
	cards   map[string]*cardprovider.Fake
	billing *paylinks.Fake
}

// newCardHarness: Paystack (adds its own fee) is the live provider; DPO
// is configured too, its rate set to 3.5% + 10.00 for the test.
func newCardHarness(t *testing.T) *cardHarness {
	t.Helper()
	cards := map[string]*cardprovider.Fake{"paystack": cardprovider.New("paystack"), "dpo": cardprovider.New("dpo")}
	billing := paylinks.New()
	sh := newSTKHarness(t, func(d *app.Deps) {
		d.CardProviders = map[string]adapters.CardProvider{"paystack": cards["paystack"], "dpo": cards["dpo"]}
		d.LiveCardProvider = "paystack"
		d.Billing = billing
	})
	ch := &cardHarness{stkHarness: sh, cards: cards, billing: billing}
	for _, rail := range []string{"card_paystack", "card_dpo"} {
		if _, err := sh.super.Exec(context.Background(), `INSERT INTO rail_accounts (id, rail_code, account_type, number, display_name,
			uses, status, verified_at) VALUES (gen_random_uuid(), $1, 'merchant', $2, 'VASPRO', '{vaspro_topups}', 'active', now())`,
			rail, "M-"+rail); err != nil {
			t.Fatal(err)
		}
	}
	return ch
}

func (ch *cardHarness) dpoRate(bps, fixed int64) {
	for i, p := range ch.ke.Cards.Providers {
		if p.Code == "dpo" {
			ch.ke.Cards.Providers[i].FeeBPS, ch.ke.Cards.Providers[i].FeeFixedMinor = &bps, &fixed
		}
	}
}

// callback is the provider's notification for ref, through the app.
func (ch *cardHarness) callback(t *testing.T, provider, ref string) error {
	t.Helper()
	_, err := ch.svc.HandleCardCallback(context.Background(), provider, app.CardCallbackToken(callbackSecret, provider), ch.cards[provider].Webhook(ref))
	return err
}

func lastRef(f *cardprovider.Fake, t *testing.T) string {
	t.Helper()
	if len(f.Checkouts) == 0 {
		t.Fatal("no hosted checkout")
	}
	return f.Checkouts[len(f.Checkouts)-1].Reference
}

// TestCardTopup: a dashboard card top-up on the live provider's hosted
// page (task 9.7b-1, OQ-51): the client pays the fee; nothing is applied
// until VASPRO asks the provider; credited once, the base amount only.
func TestCardTopup(t *testing.T) {
	ch := newCardHarness(t)
	ctx := context.Background()
	user, tenant := ch.client()
	session := uuid.New()
	ch.staff.SetEmail(user, "ada@example.test")

	t.Run("Paystack adds its own fee: the base amount is asked", func(t *testing.T) {
		top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "k1", 500000, false)
		if err != nil || top.RedirectURL == "" || top.Status != "pending" || top.FeeMinor != 0 || top.Provider != "paystack" {
			t.Fatalf("started %+v, %v", top, err)
		}
		f := ch.cards["paystack"]
		// The signed-in user's email goes to the provider (task 9.7b-2).
		if f.Checkouts[0].AmountMinor != 500000 || f.Checkouts[0].SaveCard || f.Checkouts[0].PayerEmail != "ada@example.test" {
			t.Fatalf("asked %+v", f.Checkouts[0])
		}
		ref := ch.providerRef(t, top.ID)
		// A notification before the payer has paid applies nothing.
		if err := ch.callback(t, "paystack", ref); err != nil {
			t.Fatal(err)
		}
		if got := ch.get(t, user, tenant, top.ID); got.Status != "pending" || ch.ledger.Credited(tenant) != 0 {
			t.Fatalf("before paying: %s, credited %d", got.Status, ch.ledger.Credited(tenant))
		}
		f.Pay(ref)
		for range 2 { // the notification and the payer's return: once
			if err := ch.callback(t, "paystack", ref); err != nil {
				t.Fatal(err)
			}
			if _, err := ch.svc.VerifyCardPayment(ctx, top.ID); err != nil {
				t.Fatal(err)
			}
		}
		if got := ch.get(t, user, tenant, top.ID); got.Status != "succeeded" || got.Receipt != ref {
			t.Fatalf("paid: %+v", got)
		}
		ps := ch.ledger.Postings()
		if len(ps) != 1 || ps[0].Kind != adapters.TopupDirect || ps[0].Rail != "card_paystack" || ps[0].AmountMinor != 500000 || ch.ledger.Credited(tenant) != 500000 {
			t.Fatalf("postings %+v", ps)
		}
		if data := assertEventValid(t, ch.harness, "payment_intent.succeeded", top.ID); data["method"] != "card" || data["paid_minor"] != float64(500000) {
			t.Fatalf("event %v", data)
		}
	})

	t.Run("DPO takes a final amount: VASPRO adds its fee, the base is credited", func(t *testing.T) {
		ch.svc.SetLiveCardProvider("dpo")
		defer ch.svc.SetLiveCardProvider("paystack")
		ch.dpoRate(350, 1000)
		top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "k-dpo", 100000, false)
		if err != nil || top.FeeMinor != 4500 || top.AmountMinor != 100000 {
			t.Fatalf("started %+v, %v", top, err)
		}
		f := ch.cards["dpo"]
		if f.Checkouts[len(f.Checkouts)-1].AmountMinor != 104500 {
			t.Fatalf("the payer asked %d, want 1,045.00", f.Checkouts[len(f.Checkouts)-1].AmountMinor)
		}
		before := ch.ledger.Credited(tenant)
		ref := ch.providerRef(t, top.ID)
		f.Pay(ref)
		if err := ch.callback(t, "dpo", ref); err != nil {
			t.Fatal(err)
		}
		if got := ch.ledger.Credited(tenant) - before; got != 100000 {
			t.Fatalf("credited %d, want the base 100000", got)
		}
		if n := count(t, ch.harness, `SELECT count(*) FROM payment_intents WHERE id = $1 AND fee_minor = 4500 AND card_provider = 'dpo'`, top.ID); n != 1 {
			t.Fatal("the fee isn't recorded on the payment")
		}
	})

	t.Run("a provider whose rate finance hasn't supplied takes no payment", func(t *testing.T) {
		ch.svc.SetLiveCardProvider("dpo")
		defer ch.svc.SetLiveCardProvider("paystack")
		ch.ke.Cards.Providers[0].FeeBPS, ch.ke.Cards.Providers[0].FeeFixedMinor = nil, nil // dpo's is the first entry
		before := count(t, ch.harness, `SELECT count(*) FROM payment_intents`)
		if _, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "k-norate", 100000, false); !errors.Is(err, app.ErrTopupUnavailable) {
			t.Fatalf("no rate: %v", err)
		}
		if count(t, ch.harness, `SELECT count(*) FROM payment_intents`) != before {
			t.Fatal("recorded with no rate")
		}
	})

	t.Run("declined and cancelled", func(t *testing.T) {
		for amount, want := range map[int64]struct{ status, code string }{100100: {"failed", "PAY-6505"}, 100300: {"cancelled", "PAY-6503"}, 100400: {"failed", "PAY-6507"}} {
			top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, uuid.NewString(), amount, false)
			if err != nil {
				t.Fatal(err)
			}
			ref := ch.providerRef(t, top.ID)
			ch.cards["paystack"].Pay(ref)
			if _, err := ch.svc.VerifyCardPayment(ctx, top.ID); err != nil {
				t.Fatal(err)
			}
			if got := ch.get(t, user, tenant, top.ID); got.Status != want.status || got.ErrorCode != want.code {
				t.Errorf("%d: %s %s, want %s %s", amount, got.Status, got.ErrorCode, want.status, want.code)
			}
		}
		if ch.ledger.Credited(tenant) != 600000 {
			t.Fatalf("credited %d after refusals", ch.ledger.Credited(tenant))
		}
	})

	t.Run("refused callbacks", func(t *testing.T) {
		n := ch.cards["paystack"].Webhook("paystack_000001")
		if _, err := ch.svc.HandleCardCallback(ctx, "paystack", "wrong-token", n); !errors.Is(err, app.ErrBadCallback) {
			t.Fatalf("a wrong path token: %v", err)
		}
		n.Body[len(n.Body)/2] ^= 1
		if _, err := ch.svc.HandleCardCallback(ctx, "paystack", app.CardCallbackToken(callbackSecret, "paystack"), n); !errors.Is(err, app.ErrBadCallback) {
			t.Fatalf("a bad signature: %v", err)
		}
		if _, err := ch.svc.HandleCardCallback(ctx, "stripe", app.CardCallbackToken(callbackSecret, "stripe"), n); !errors.Is(err, app.ErrBadCallback) {
			t.Fatalf("an unknown provider: %v", err)
		}
		// A payment VASPRO doesn't know is acknowledged and ignored.
		if err := ch.callback(t, "paystack", "paystack_999999"); err != nil {
			t.Fatalf("an unknown payment: %v", err)
		}
	})

	t.Run("refusals at the start", func(t *testing.T) {
		reader := uuid.New()
		ch.accounts.Grant(reader, tenant, "KE", "KES", app.PermBillingRead)
		if _, err := ch.svc.StartCardTopup(ctx, reader, session, tenant, "kr", 100000, false); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("a reader: %v", err)
		}
		if _, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "kz", 0, false); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("nothing: %v", err)
		}
		// A user identity has no email for, or identity down: nothing
		// recorded, nothing asked of the provider.
		noEmail := uuid.New()
		ch.accounts.Grant(noEmail, tenant, "KE", "KES", app.PermBillingRead, app.PermBillingManage)
		ch.staff.SetEmail(noEmail, "")
		before := len(ch.cards["paystack"].Checkouts)
		if _, err := ch.svc.StartCardTopup(ctx, noEmail, session, tenant, "ke", 100000, false); !errors.Is(err, adapters.ErrNoEmail) {
			t.Fatalf("no email: %v", err)
		}
		if len(ch.cards["paystack"].Checkouts) != before || count(t, ch.harness, `SELECT count(*) FROM payment_intents WHERE idempotency_key = 'ke'`) != 0 {
			t.Fatal("a payment with no email was started")
		}
		ch.cards["paystack"].FailWith(errors.New("down"))
		top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "kd", 100000, false)
		ch.cards["paystack"].FailWith(nil)
		if err == nil || top.Status == "pending" {
			t.Fatalf("the provider down: %+v, %v", top, err)
		}
	})

	t.Run("the sandbox's fake never takes a live payment", func(t *testing.T) {
		bare := newSTKHarness(t, func(d *app.Deps) {
			d.CardProviders = map[string]adapters.CardProvider{"paystack": cardprovider.New("x").Sandbox()}
			d.LiveCardProvider = "paystack"
		})
		u, tn := bare.client()
		if _, err := bare.svc.StartCardTopup(ctx, u, session, tn, "ks", 100000, false); !errors.Is(err, app.ErrTopupUnavailable) {
			t.Fatalf("a sandbox provider for live money: %v", err)
		}
	})
}

func (ch *cardHarness) providerRef(t *testing.T, intent uuid.UUID) string {
	t.Helper()
	var ref string
	if err := ch.super.QueryRow(context.Background(), `SELECT coalesce(provider_reference, '') FROM payment_intents WHERE id = $1`, intent).Scan(&ref); err != nil || ref == "" {
		t.Fatalf("no provider reference for %s (%v)", intent, err)
	}
	return ref
}

// TestSavedCards: a card saved with consent and step-up on its first,
// customer-initiated payment (OQ-51); only the provider's token, sealed,
// and what shows it; listed, removed with step-up.
func TestSavedCards(t *testing.T) {
	ch := newCardHarness(t)
	ctx := context.Background()
	user, tenant := ch.client()
	session := uuid.New()
	ch.staff.SetEmail(user, "ada@example.test")

	if _, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "ks1", 100000, true); !errors.Is(err, app.ErrStepUpRequired) {
		t.Fatalf("saving without step-up: %v", err)
	}
	ch.staff.StepUp(user, session)
	top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "ks2", 100000, true)
	if err != nil || !ch.cards["paystack"].Checkouts[len(ch.cards["paystack"].Checkouts)-1].SaveCard {
		t.Fatalf("started %+v, %v", top, err)
	}
	ref := ch.providerRef(t, top.ID)
	ch.cards["paystack"].Pay(ref)
	if err := ch.callback(t, "paystack", ref); err != nil {
		t.Fatal(err)
	}
	cards, err := ch.svc.ListCards(ctx, user, tenant)
	if err != nil || len(cards) != 1 {
		t.Fatalf("cards %+v, %v", cards, err)
	}
	c := cards[0]
	if c.Provider != "paystack" || c.Brand != "visa" || c.Last4 != "4242" || c.ExpMonth != 12 || c.ExpYear != 2030 || c.Status != "active" {
		t.Fatalf("card %+v", c)
	}
	var sealed []byte
	var consented uuid.UUID
	var email string
	if err := ch.super.QueryRow(ctx, `SELECT token_ciphertext, consented_by, payer_email FROM card_payment_methods WHERE id = $1 AND first_intent_id = $2`,
		c.ID, top.ID).Scan(&sealed, &consented, &email); err != nil || consented != user || email != "ada@example.test" {
		t.Fatalf("the stored card (%v): consented by %s, email %q", err, consented, email)
	}
	if bytes.Contains(sealed, []byte("tok_"+ref)) {
		t.Fatal("the provider's token is stored in the clear")
	}
	// The callback again saves nothing more.
	if err := ch.callback(t, "paystack", ref); err != nil {
		t.Fatal(err)
	}
	if n := count(t, ch.harness, `SELECT count(*) FROM card_payment_methods`); n != 1 {
		t.Fatalf("%d cards", n)
	}

	t.Run("a provider that doesn't save cards", func(t *testing.T) {
		bare := newSTKHarness(t, func(d *app.Deps) {
			d.CardProviders = map[string]adapters.CardProvider{"paystack": cardprovider.New("paystack").WithoutSavedCards()}
			d.LiveCardProvider = "paystack"
		})
		u, tn := bare.client()
		bare.staff.StepUp(u, session)
		if _, err := bare.svc.StartCardTopup(ctx, u, session, tn, "kx", 100000, true); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("save: %v", err)
		}
	})

	t.Run("an expired card shows expired", func(t *testing.T) {
		ch.clk.Set(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC))
		defer ch.clk.Set(time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC))
		if cards, _ := ch.svc.ListCards(ctx, user, tenant); len(cards) != 1 || cards[0].Status != "expired" {
			t.Fatalf("cards %+v", cards)
		}
	})

	t.Run("removed with step-up; another account can't", func(t *testing.T) {
		stranger, other := uuid.New(), uuid.New()
		ch.accounts.Grant(stranger, other, "KE", "KES", app.PermBillingRead, app.PermBillingManage)
		ch.staff.StepUp(stranger, session)
		if err := ch.svc.RemoveCard(ctx, stranger, session, other, c.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("another account: %v", err)
		}
		fresh := uuid.New()
		if err := ch.svc.RemoveCard(ctx, user, fresh, tenant, c.ID); !errors.Is(err, app.ErrStepUpRequired) {
			t.Fatalf("no step-up: %v", err)
		}
		if err := ch.svc.RemoveCard(ctx, user, session, tenant, c.ID); err != nil {
			t.Fatal(err)
		}
		if cards, _ := ch.svc.ListCards(ctx, user, tenant); len(cards) != 0 {
			t.Fatalf("listed after removal: %+v", cards)
		}
		if err := ch.svc.RemoveCard(ctx, user, session, tenant, c.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("removed again: %v", err)
		}
	})
}

// TestCardPayNow: a Pay now link paid by card (OQ-51: no saving there):
// the balance, not rounded, plus any fee VASPRO adds; the receivable
// credited and billing told.
func TestCardPayNow(t *testing.T) {
	ch := newCardHarness(t)
	ctx := context.Background()
	_, tenant := ch.client()
	ih := &invoiceHarness{stkHarness: ch.stkHarness, billing: ch.billing}
	token, l := ih.link(tenant, "recurring", "receivable", 35064)

	top, err := ch.svc.PayInvoiceCheckoutByCard(ctx, token, "kc1")
	if err != nil || top.RedirectURL == "" {
		t.Fatalf("started %+v, %v", top, err)
	}
	f := ch.cards["paystack"]
	// The invoice's billing email goes to the provider (task 9.7b-2).
	if last := f.Checkouts[len(f.Checkouts)-1]; last.AmountMinor != 35064 || last.SaveCard || last.PayerEmail != "billing@example.com" {
		t.Fatalf("asked %+v", last)
	}
	ref := ch.providerRef(t, top.ID)
	f.Pay(ref)
	if err := ch.callback(t, "paystack", ref); err != nil {
		t.Fatal(err)
	}
	if ch.ledger.Receivable(tenant) != 35064 {
		t.Fatalf("receivable %d", ch.ledger.Receivable(tenant))
	}
	data := assertEventValid(t, ch.harness, "invoice_payment.posted", top.ID)
	if data["invoice_id"] != l.InvoiceID.String() || data["amount_minor"] != float64(35064) || data["source"] != "pay_now" {
		t.Fatalf("event %v", data)
	}
	// The page's attempts are shared with M-Pesa's.
	if got, err := ch.svc.GetInvoiceCheckoutPayment(ctx, token, top.ID); err != nil || got.Status != "succeeded" {
		t.Fatalf("the page's payment %+v, %v", got, err)
	}
}

// TestCardAutoPay: billing's card_charge.requested charges the saved
// card, merchant-initiated (task 9.7b-1): the receivable credited and
// invoice_payment.posted with source auto_pay_card; once per invoice; a
// card that isn't the account's, removed or expired is refused, and a
// declined charge just leaves the invoice for Pay now.
func TestCardAutoPay(t *testing.T) {
	ch := newCardHarness(t)
	ctx := context.Background()
	user, tenant := ch.client()
	session := uuid.New()
	ch.staff.StepUp(user, session)
	ch.staff.SetEmail(user, "ada@example.test")
	top, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "save", 100000, true)
	if err != nil {
		t.Fatal(err)
	}
	ref := ch.providerRef(t, top.ID)
	ch.cards["paystack"].Pay(ref)
	if err := ch.callback(t, "paystack", ref); err != nil {
		t.Fatal(err)
	}
	cards, _ := ch.svc.ListCards(ctx, user, tenant)
	card := cards[0].ID
	request := func(tenant, card, invoice uuid.UUID, amount int64) []byte {
		env, err := platformevents.New(uuid.New(), "card_charge.requested", 1, tenant, time.Now().UTC(), "", map[string]any{
			"tenant_id": tenant, "invoice_id": invoice, "card_id": card, "amount_minor": amount, "currency": "KES", "credits": "receivable",
			"number": "VKE-INV-000007",
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		return raw
	}

	invoice := uuid.New()
	ev := request(tenant, card, invoice, 116000)
	for range 3 {
		if err := ch.svc.HandleCardChargeRequested(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	// Another request for the same invoice charges nothing more either.
	if err := ch.svc.HandleCardChargeRequested(ctx, request(tenant, card, invoice, 116000)); err != nil {
		t.Fatal(err)
	}
	if n := len(ch.cards["paystack"].Charges); n != 1 || ch.cards["paystack"].Charges[0].PayerEmail != "ada@example.test" {
		t.Fatalf("%d charges for one invoice: %+v", n, ch.cards["paystack"].Charges)
	}
	if ch.ledger.Receivable(tenant) != 116000 {
		t.Fatalf("receivable %d", ch.ledger.Receivable(tenant))
	}
	// Dunning's retry names its step (task 9.8): charged once more, once.
	retry := func(attempt string) []byte {
		env, _ := platformevents.New(uuid.New(), "card_charge.requested", 1, tenant, time.Now().UTC(), "", map[string]any{
			"tenant_id": tenant, "invoice_id": invoice, "card_id": card, "amount_minor": 116000, "currency": "KES", "credits": "receivable",
			"number": "VKE-INV-000007", "attempt": attempt})
		raw, _ := json.Marshal(env)
		return raw
	}
	for range 2 {
		if err := ch.svc.HandleCardChargeRequested(ctx, retry("due")); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(ch.cards["paystack"].Charges); n != 2 {
		t.Fatalf("%d charges after the due date's retry, want 2", n)
	}
	if n := count(t, ch.harness, `SELECT count(*) FROM payment_intents WHERE idempotency_key = $1`, "auto_pay_card:"+invoice.String()+":due"); n != 1 {
		t.Fatalf("%d retry intents", n)
	}
	var intent uuid.UUID
	if err := ch.super.QueryRow(ctx, `SELECT id FROM payment_intents WHERE invoice_id = $1 AND card_payment_method_id = $2 AND idempotency_key = $3`,
		invoice, card, "auto_pay_card:"+invoice.String()).Scan(&intent); err != nil {
		t.Fatal(err)
	}
	if data := assertEventValid(t, ch.harness, "invoice_payment.posted", intent); data["source"] != "auto_pay_card" {
		t.Fatalf("event %v", data)
	}

	t.Run("declined: nothing credited", func(t *testing.T) {
		before := ch.ledger.Receivable(tenant)
		if err := ch.svc.HandleCardChargeRequested(ctx, request(tenant, card, uuid.New(), 100100)); err != nil {
			t.Fatal(err)
		}
		if ch.ledger.Receivable(tenant) != before {
			t.Fatal("a declined charge credited")
		}
	})

	t.Run("refused cards charge nothing", func(t *testing.T) {
		charges := len(ch.cards["paystack"].Charges)
		other := uuid.New()
		ch.accounts.Grant(uuid.New(), other, "KE", "KES", app.PermBillingRead)
		for name, ev := range map[string][]byte{
			"another account's card":    request(other, card, uuid.New(), 1000),
			"a card that doesn't exist": request(tenant, uuid.New(), uuid.New(), 1000),
		} {
			if err := ch.svc.HandleCardChargeRequested(ctx, ev); err != nil {
				t.Fatalf("%s: %v (dropped, not retried)", name, err)
			}
		}
		ch.clk.Set(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC))
		if err := ch.svc.HandleCardChargeRequested(ctx, request(tenant, card, uuid.New(), 1000)); err != nil {
			t.Fatal(err)
		}
		ch.clk.Set(time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC))
		if err := ch.svc.RemoveCard(ctx, user, session, tenant, card); err != nil {
			t.Fatal(err)
		}
		if err := ch.svc.HandleCardChargeRequested(ctx, request(tenant, card, uuid.New(), 1000)); err != nil {
			t.Fatal(err)
		}
		if len(ch.cards["paystack"].Charges) != charges {
			t.Fatal("a refused card was charged")
		}
	})
}

// TestCardSweep: a card payment nobody told VASPRO about is asked about
// once it's due: applied if paid, expired when the provider still has
// nothing past the give-up time.
func TestCardSweep(t *testing.T) {
	ch := newCardHarness(t)
	ctx := context.Background()
	user, tenant := ch.client()
	session := uuid.New()
	paid, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "kp", 100000, false)
	if err != nil {
		t.Fatal(err)
	}
	abandoned, err := ch.svc.StartCardTopup(ctx, user, session, tenant, "ka", 200000, false)
	if err != nil {
		t.Fatal(err)
	}
	ch.cards["paystack"].Pay(ch.providerRef(t, paid.ID))
	ch.clk.Advance(29 * time.Minute)
	if _, err := ch.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ch.get(t, user, tenant, paid.ID); got.Status != "pending" {
		t.Fatalf("asked before it was due: %s", got.Status)
	}
	ch.clk.Advance(2 * time.Minute)
	if _, err := ch.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ch.get(t, user, tenant, paid.ID); got.Status != "succeeded" || ch.ledger.Credited(tenant) != 100000 {
		t.Fatalf("paid but unannounced: %s, credited %d", got.Status, ch.ledger.Credited(tenant))
	}
	if got := ch.get(t, user, tenant, abandoned.ID); got.Status != "pending" {
		t.Fatalf("abandoned, before giving up: %s", got.Status)
	}
	ch.clk.Advance(app.DefaultSTKGiveUp)
	if _, err := ch.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ch.get(t, user, tenant, abandoned.ID); got.Status != "expired" || got.ErrorCode != "PAY-6508" {
		t.Fatalf("abandoned: %s %s", got.Status, got.ErrorCode)
	}
}

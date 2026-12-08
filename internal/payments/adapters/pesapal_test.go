package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters/cardcontract"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/pesapal"
)

const (
	pesapalTestKey    = "fake-pesapal-consumer-key"    //nolint:gosec // G101: a made-up test key; gitleaks:allow
	pesapalTestSecret = "fake-pesapal-consumer-secret" //nolint:gosec // G101: a made-up test secret; gitleaks:allow
)

// newPesapal is the adapter against the fake, its IPN registered.
func newPesapal(t *testing.T) (*adapters.Pesapal, *pesapal.Fake, *staticCards) {
	t.Helper()
	fake := pesapal.New(pesapalTestKey, pesapalTestSecret)
	t.Cleanup(fake.Close)
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_pesapal": {"consumer_key": pesapalTestKey, "consumer_secret": pesapalTestSecret}}}
	p := adapters.NewPesapal(adapters.CardConfig{BaseURL: fake.URL(), Rail: "card_pesapal", Credentials: src})
	ipn, err := p.RegisterNotifications(context.Background(), uuid.New(), "https://vaspro.example.test/v1/payments/callbacks/cards/pesapal/tok")
	if err != nil || ipn == "" {
		t.Fatalf("registering the IPN: %q, %v", ipn, err)
	}
	src.creds["card_pesapal"]["ipn_id"] = ipn
	return p, fake, src
}

// TestPesapal_Contract: the Pesapal adapter keeps the card port's
// contract over Pesapal's wire format (task 9.7b-2). It saves no cards.
func TestPesapal_Contract(t *testing.T) {
	p, fake, _ := newPesapal(t)
	cardcontract.Run(t, cardcontract.Subject{
		Provider: p,
		Pay:      func(_ *testing.T, ref string) { fake.Pay(ref) },
		Webhook:  func(_ *testing.T, ref string) adapters.CardNotification { return fake.Webhook(ref) },
		Succeeds: 100000, Declines: 100100, Pending: 100200, Currency: "KES",
	})
}

// TestPesapal_Wire: what Pesapal is sent and how its answers are read
// (task 9.7b-2): decimal amounts, never floats; the IPN registered and
// named; the payer's email; the IPN answered as Pesapal expects, by GET
// and POST; a token reused, and fetched again when refused.
func TestPesapal_Wire(t *testing.T) {
	ctx := context.Background()
	p, fake, src := newPesapal(t)

	t.Run("the order Pesapal gets", func(t *testing.T) {
		long := ""
		for range 30 {
			long += "Top-up "
		}
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "0193f2a0-0000-7000-8000-000000000001",
			AmountMinor: 104550, Currency: "KES", Description: long, ReturnURL: "https://vaspro.example.test/pay/card/return/x", PayerEmail: "ada@example.test"})
		if err != nil || c.ProviderReference == "" {
			t.Fatalf("checkout %+v, %v", c, err)
		}
		in := fake.Submitted[len(fake.Submitted)-1]
		billing, _ := in["billing_address"].(map[string]any)
		if in["amount"] != json.Number("1045.50") || in["currency"] != "KES" || in["notification_id"] != src.creds["card_pesapal"]["ipn_id"] ||
			in["callback_url"] != "https://vaspro.example.test/pay/card/return/x" || billing["email_address"] != "ada@example.test" ||
			len(in["description"].(string)) > 100 {
			t.Fatalf("order %v", in)
		}
		fake.Pay(c.ProviderReference)
		got, err := p.VerifyPayment(ctx, c.ProviderReference)
		if err != nil || got.Status != adapters.CardSucceeded || got.PaidMinor != 104550 || got.ProviderReference != c.ProviderReference {
			t.Fatalf("verify %+v, %v", got, err)
		}
	})

	t.Run("outcomes", func(t *testing.T) {
		for amount, want := range map[int64]struct {
			status adapters.CardStatus
			code   string
		}{
			100100: {adapters.CardFailed, "insufficient_funds"}, 100300: {adapters.CardCancelled, "cancelled_by_payer"},
			100400: {adapters.CardFailed, "3ds_authentication_failed"}, 100200: {adapters.CardPending, ""},
		} {
			c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: amount,
				Currency: "KES", PayerEmail: "ada@example.test"})
			if err != nil {
				t.Fatal(err)
			}
			fake.Pay(c.ProviderReference)
			got, err := p.VerifyPayment(ctx, c.ProviderReference)
			if err != nil || got.Status != want.status || got.FailureCode != want.code || got.PaidMinor != 0 {
				t.Errorf("%d: %+v, %v; want %v %q", amount, got, err, want.status, want.code)
			}
		}
	})

	t.Run("the IPN, by GET and by POST, answered as Pesapal expects", func(t *testing.T) {
		n := fake.Webhook("trk-1")
		w, err := p.ParseWebhook(ctx, n)
		if err != nil || w.ProviderReference != "trk-1" || w.Ack.ContentType != "application/json" {
			t.Fatalf("GET: %+v, %v", w, err)
		}
		var ack map[string]any
		if err := json.Unmarshal(w.Ack.Body, &ack); err != nil || ack["orderNotificationType"] != "IPNCHANGE" || ack["orderTrackingId"] != "trk-1" ||
			ack["status"] != float64(200) {
			t.Fatalf("ack %s", w.Ack.Body)
		}
		body, _ := json.Marshal(map[string]string{"OrderTrackingId": "trk-2", "OrderNotificationType": "IPNCHANGE", "OrderMerchantReference": "m-2"})
		if w, err := p.ParseWebhook(ctx, adapters.CardNotification{Header: http.Header{}, Query: url.Values{}, Body: body}); err != nil || w.ProviderReference != "trk-2" {
			t.Fatalf("POST: %+v, %v", w, err)
		}
		for name, q := range map[string]url.Values{
			"another notification type": {"OrderTrackingId": {"trk-1"}, "OrderNotificationType": {"RECURRING"}},
			"no tracking ID":            {"OrderNotificationType": {"IPNCHANGE"}},
		} {
			if _, err := p.ParseWebhook(ctx, adapters.CardNotification{Header: http.Header{}, Query: q}); !errors.Is(err, adapters.ErrBadCardWebhook) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("a token is reused, and fetched again when Pesapal refuses it", func(t *testing.T) {
		before := fake.TokenIssues
		for range 3 {
			if _, err := p.VerifyPayment(ctx, "trk-unknown"); err == nil {
				t.Fatal("an unknown order answered")
			}
		}
		if fake.TokenIssues != before {
			t.Fatalf("%d tokens for 3 calls", fake.TokenIssues-before)
		}
		fake.ExpireTokens()
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000,
			Currency: "KES", PayerEmail: "ada@example.test"}); err != nil || fake.TokenIssues != before+1 {
			t.Fatalf("after expiry: %v, %d new tokens", err, fake.TokenIssues-before)
		}
	})

	t.Run("refused: no email, no IPN registered, saving a card", func(t *testing.T) {
		n := len(fake.Submitted)
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000, Currency: "KES"}); err == nil {
			t.Fatal("no email accepted")
		}
		ipn := src.creds["card_pesapal"]["ipn_id"]
		delete(src.creds["card_pesapal"], "ipn_id")
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000,
			Currency: "KES", PayerEmail: "ada@example.test"}); err == nil {
			t.Fatal("no IPN accepted")
		}
		src.creds["card_pesapal"]["ipn_id"] = ipn
		if _, err := p.ChargeSaved(ctx, "tok", adapters.CardChargeRequest{IntentID: uuid.New(), Reference: "r", AmountMinor: 100000, Currency: "KES"}); !errors.Is(err, adapters.ErrCardsUnsupported) {
			t.Fatalf("a saved card charged: %v", err)
		}
		if len(fake.Submitted) != n {
			t.Fatal("Pesapal was sent a refused order")
		}
	})

	t.Run("refunds, through the payment's confirmation code", func(t *testing.T) {
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000,
			Currency: "KES", PayerEmail: "ada@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Refund(ctx, c.ProviderReference, 50000); err == nil {
			t.Fatal("an unpaid order refunded")
		}
		fake.Pay(c.ProviderReference)
		if r, err := p.Refund(ctx, c.ProviderReference, 50000); err != nil || r.AmountMinor != 50000 {
			t.Fatalf("half: %+v, %v", r, err)
		}
		last := fake.Refunds[len(fake.Refunds)-1]
		if last["amount"] != "500.00" || last["confirmation_code"] == "" {
			t.Fatalf("refund sent %v", last)
		}
		if _, err := p.Refund(ctx, c.ProviderReference, 100000); err == nil {
			t.Fatal("more than paid refunded")
		}
	})

	t.Run("Pesapal down, or the keys refused", func(t *testing.T) {
		fake.Down(true)
		if _, err := p.VerifyPayment(ctx, "trk-1"); !errors.Is(err, adapters.ErrCardProvider) {
			t.Fatalf("down: %v", err)
		}
		fake.Down(false)
		good := src.creds["card_pesapal"]["consumer_secret"]
		src.creds["card_pesapal"]["consumer_secret"] = "wrong"
		defer func() { src.creds["card_pesapal"]["consumer_secret"] = good }()
		if err := p.CheckCredentials(ctx, uuid.New()); !errors.Is(err, adapters.ErrCardCredentials) {
			t.Fatalf("a wrong secret: %v", err)
		}
		src.creds["card_pesapal"]["consumer_secret"] = good
		if err := p.CheckCredentials(ctx, uuid.New()); err != nil {
			t.Fatalf("the right keys: %v", err)
		}
	})
}

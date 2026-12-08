package adapters_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters/cardcontract"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/paystack"
)

// staticCards is a card credential source with fixed credentials per
// rail, recording which account was asked for.
type staticCards struct {
	creds map[string]adapters.CardCredentials
	asked []uuid.UUID
	err   error
}

func (s *staticCards) CardCredentials(_ context.Context, rail string, account uuid.UUID) (adapters.CardCredentials, error) {
	s.asked = append(s.asked, account)
	if s.err != nil {
		return nil, s.err
	}
	c, ok := s.creds[rail]
	if !ok {
		return nil, errors.New("no credentials")
	}
	return c, nil
}

const paystackTestSecret = "sk_test_fake_paystack_secret" //nolint:gosec // G101: a made-up test key; gitleaks:allow

func newPaystack(t *testing.T) (*adapters.Paystack, *paystack.Fake, *staticCards) {
	t.Helper()
	fake := paystack.New(paystackTestSecret)
	t.Cleanup(fake.Close)
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_paystack": {"secret_key": paystackTestSecret}}}
	return adapters.NewPaystack(adapters.CardConfig{BaseURL: fake.URL(), Rail: "card_paystack", Credentials: src}), fake, src
}

// TestPaystack_Contract: the Paystack adapter keeps the card port's
// contract over Paystack's wire format (task 9.7b-2).
func TestPaystack_Contract(t *testing.T) {
	p, fake, _ := newPaystack(t)
	cardcontract.Run(t, cardcontract.Subject{
		Provider: p,
		Pay:      func(_ *testing.T, ref string) { fake.Pay(ref) },
		Webhook:  func(_ *testing.T, ref string) adapters.CardNotification { return fake.Webhook(ref) },
		Signed:   true, Succeeds: 100000, Declines: 100100, Pending: 100200, Currency: "KES",
	})
}

// TestPaystack_Wire: what Paystack is sent and how its answers are read
// (task 9.7b-2): amounts in cents, the payer's email, the consent to
// save in the metadata; with fees passed to the customer, the requested
// amount is what VASPRO receives (OQ-51, your answer of 7 Dec).
func TestPaystack_Wire(t *testing.T) {
	ctx := context.Background()
	p, fake, src := newPaystack(t)

	t.Run("the request Paystack gets", func(t *testing.T) {
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "ref-wire-1", AmountMinor: 104550,
			Currency: "KES", Description: "Top-up", ReturnURL: "https://vaspro.example.test/pay/card/return/x",
			CallbackURL: "https://vaspro.example.test/cb", SaveCard: true, PayerEmail: "ada@example.test"})
		if err != nil || c.ProviderReference != "ref-wire-1" {
			t.Fatalf("checkout %+v, %v", c, err)
		}
		in := fake.Initialized[len(fake.Initialized)-1]
		meta, _ := in["metadata"].(map[string]any)
		if in["amount"] != float64(104550) || in["currency"] != "KES" || in["email"] != "ada@example.test" || in["reference"] != "ref-wire-1" ||
			in["callback_url"] != "https://vaspro.example.test/pay/card/return/x" || meta["save_card"] != true {
			t.Fatalf("initialize %v", in)
		}
		if ch, ok := in["channels"].([]any); !ok || len(ch) != 1 || ch[0] != "card" {
			t.Fatalf("channels %v", in["channels"])
		}
	})

	t.Run("no email is refused before Paystack", func(t *testing.T) {
		n := len(fake.Initialized)
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "ref-noemail", AmountMinor: 100000, Currency: "KES"}); err == nil {
			t.Fatal("accepted")
		}
		if len(fake.Initialized) != n {
			t.Fatal("Paystack was called")
		}
	})

	t.Run("fees passed to the customer: the requested amount is received", func(t *testing.T) {
		fake.PassFees(150)
		defer fake.PassFees(0)
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "ref-fee-1", AmountMinor: 100000,
			Currency: "KES", PayerEmail: "ada@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		fake.Pay(c.ProviderReference)
		got, err := p.VerifyPayment(ctx, c.ProviderReference)
		if err != nil || got.Status != adapters.CardSucceeded || got.PaidMinor != 100000 || got.Card != nil {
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
			ref := "ref-out-" + uuid.NewString()[:8]
			if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: ref, AmountMinor: amount,
				Currency: "KES", PayerEmail: "ada@example.test"}); err != nil {
				t.Fatal(err)
			}
			fake.Pay(ref)
			got, err := p.VerifyPayment(ctx, ref)
			if err != nil || got.Status != want.status || got.FailureCode != want.code || got.PaidMinor != 0 {
				t.Errorf("%d: %+v, %v; want %v %q", amount, got, err, want.status, want.code)
			}
		}
	})

	t.Run("a webhook signed with another key, or not at all, is refused", func(t *testing.T) {
		n := fake.Webhook("ref-wire-1")
		other := paystack.New("sk_test_another_key") //nolint:gosec // G101: a made-up test key; gitleaks:allow
		defer other.Close()
		n.Header.Set(paystack.SignatureHeader, other.Sign(n.Body))
		if _, err := p.ParseWebhook(ctx, n); !errors.Is(err, adapters.ErrBadCardWebhook) {
			t.Fatalf("another key: %v", err)
		}
		n.Header.Del(paystack.SignatureHeader)
		if _, err := p.ParseWebhook(ctx, n); !errors.Is(err, adapters.ErrBadCardWebhook) {
			t.Fatalf("unsigned: %v", err)
		}
		if w, err := p.ParseWebhook(ctx, fake.Webhook("ref-wire-1")); err != nil || len(w.Ack.Body) != 0 {
			t.Fatalf("a plain OK expected: %+v, %v", w, err)
		}
	})

	t.Run("Paystack down, or the key refused", func(t *testing.T) {
		fake.Down(true)
		if _, err := p.VerifyPayment(ctx, "ref-wire-1"); !errors.Is(err, adapters.ErrCardProvider) {
			t.Fatalf("down: %v", err)
		}
		fake.Down(false)
		src.creds["card_paystack"] = adapters.CardCredentials{"secret_key": "sk_test_wrong"} //nolint:gosec // G101: a made-up test key; gitleaks:allow
		defer func() { src.creds["card_paystack"] = adapters.CardCredentials{"secret_key": paystackTestSecret} }()
		if _, err := p.VerifyPayment(ctx, "ref-wire-1"); !errors.Is(err, adapters.ErrCardCredentials) {
			t.Fatalf("a wrong key: %v", err)
		}
		if err := p.CheckCredentials(ctx, uuid.New()); !errors.Is(err, adapters.ErrCardCredentials) {
			t.Fatalf("checking a wrong key: %v", err)
		}
		src.creds["card_paystack"] = adapters.CardCredentials{"secret_key": paystackTestSecret}
		account := uuid.New()
		if err := p.CheckCredentials(ctx, account); err != nil || src.asked[len(src.asked)-1] != account {
			t.Fatalf("checking the key: %v, asked %v", err, src.asked)
		}
	})

	t.Run("no secret key", func(t *testing.T) {
		src.creds["card_paystack"] = adapters.CardCredentials{}
		defer func() { src.creds["card_paystack"] = adapters.CardCredentials{"secret_key": paystackTestSecret} }()
		if _, err := p.VerifyPayment(ctx, "ref-wire-1"); err == nil {
			t.Fatal("no key accepted")
		}
		// Not refused as forged: answered with an error, so Paystack retries.
		if _, err := p.ParseWebhook(ctx, fake.Webhook("ref-wire-1")); err == nil || errors.Is(err, adapters.ErrBadCardWebhook) {
			t.Fatalf("a webhook with no key to check it: %v", err)
		}
	})
}

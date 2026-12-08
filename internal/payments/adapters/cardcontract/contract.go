// Package cardcontract is the card port's contract (task 9.7b): the
// scenarios every CardProvider must pass, run against the fake now and
// against each provider's adapter, over its wire format, in 9.7b-2.
package cardcontract

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// Subject is a provider under test and how to act as its payer.
type Subject struct {
	Provider adapters.CardProvider
	// Pay is the payer finishing the hosted page for a payment.
	Pay func(t *testing.T, providerReference string)
	// Webhook is the provider's notification about a payment, as it
	// would arrive.
	Webhook func(t *testing.T, providerReference string) adapters.CardNotification
	// Signed: the provider signs its notifications, so a changed byte is
	// refused. An unsigned one only names a payment to ask about.
	Signed bool
	// Succeeds, Declines and Pending are amounts the provider answers
	// that way, in minor units.
	Succeeds, Declines, Pending int64
	Currency                    string
}

// Run runs the contract.
func Run(t *testing.T, s Subject) {
	ctx := context.Background()
	p := s.Provider
	checkout := func(t *testing.T, amount int64, save bool) adapters.CardCheckout {
		t.Helper()
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "ref-" + uuid.NewString()[:8],
			AmountMinor: amount, Currency: s.Currency, Description: "Top-up", ReturnURL: "https://vaspro.example.test/pay/card/return",
			CallbackURL: "https://vaspro.example.test/v1/payments/callbacks/cards/x", SaveCard: save, PayerEmail: "payer@example.test"})
		if err != nil {
			t.Fatalf("CreateHostedCheckout: %v", err)
		}
		if !strings.HasPrefix(c.RedirectURL, "https://") || c.ProviderReference == "" {
			t.Fatalf("checkout %+v: an https page and a reference", c)
		}
		return c
	}

	t.Run("a real provider serves live only", func(t *testing.T) {
		if (p.Code() == "fake") != (p.Environment() == environment.Sandbox) {
			t.Fatalf("%s serves %s", p.Code(), p.Environment())
		}
	})

	t.Run("pending until the payer pays, then succeeded for the amount", func(t *testing.T) {
		c := checkout(t, s.Succeeds, false)
		if got, err := p.VerifyPayment(ctx, c.ProviderReference); err != nil || got.Status != adapters.CardPending {
			t.Fatalf("before paying: %+v, %v", got, err)
		}
		s.Pay(t, c.ProviderReference)
		got, err := p.VerifyPayment(ctx, c.ProviderReference)
		if err != nil || got.Status != adapters.CardSucceeded || got.PaidMinor != s.Succeeds || got.Currency != s.Currency || got.Card != nil {
			t.Fatalf("paid: %+v, %v", got, err)
		}
	})

	t.Run("declined", func(t *testing.T) {
		c := checkout(t, s.Declines, false)
		s.Pay(t, c.ProviderReference)
		if got, err := p.VerifyPayment(ctx, c.ProviderReference); err != nil || got.Status != adapters.CardFailed || got.PaidMinor != 0 || got.FailureCode == "" {
			t.Fatalf("declined: %+v, %v", got, err)
		}
	})

	t.Run("a webhook names its payment; a tampered or unreadable one is refused", func(t *testing.T) {
		c := checkout(t, s.Succeeds, false)
		n := s.Webhook(t, c.ProviderReference)
		if w, err := p.ParseWebhook(ctx, n); err != nil || w.ProviderReference != c.ProviderReference {
			t.Fatalf("webhook: %+v, %v", w, err)
		}
		if s.Signed {
			tampered := n
			tampered.Body = append([]byte(nil), n.Body...)
			tampered.Body[len(tampered.Body)/2] ^= 1
			if _, err := p.ParseWebhook(ctx, tampered); !errors.Is(err, adapters.ErrBadCardWebhook) {
				t.Fatalf("tampered: %v", err)
			}
		}
		if _, err := p.ParseWebhook(ctx, adapters.CardNotification{Header: n.Header, Query: url.Values{}, Body: []byte("not a notification")}); !errors.Is(err, adapters.ErrBadCardWebhook) {
			t.Fatalf("unreadable: %v", err)
		}
	})

	t.Run("an unknown payment is never succeeded", func(t *testing.T) {
		if got, err := p.VerifyPayment(ctx, "no-such-payment"); err == nil && got.Status == adapters.CardSucceeded {
			t.Fatalf("unknown: %+v", got)
		}
	})

	if !p.SavedCards() {
		t.Run("saving a card is refused", func(t *testing.T) {
			if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "r", AmountMinor: s.Succeeds,
				Currency: s.Currency, SaveCard: true}); !errors.Is(err, adapters.ErrCardsUnsupported) {
				t.Fatalf("save: %v", err)
			}
		})
		return
	}
	t.Run("a saved card, then charged without the payer", func(t *testing.T) {
		c := checkout(t, s.Succeeds, true)
		s.Pay(t, c.ProviderReference)
		got, err := p.VerifyPayment(ctx, c.ProviderReference)
		if err != nil || got.Status != adapters.CardSucceeded || got.Card == nil || got.Card.Token == "" || len(got.Card.Last4) != 4 ||
			got.Card.ExpMonth < 1 || got.Card.ExpMonth > 12 || got.Card.Brand == "" || got.Card.Email != "payer@example.test" {
			t.Fatalf("saved: %+v, %v", got, err)
		}
		charged, err := p.ChargeSaved(ctx, got.Card.Token, adapters.CardChargeRequest{IntentID: uuid.New(), Reference: "auto-1-" + uuid.NewString()[:8],
			AmountMinor: s.Succeeds, Currency: s.Currency, PayerEmail: got.Card.Email})
		if err != nil || charged.Status != adapters.CardSucceeded || charged.PaidMinor != s.Succeeds || charged.ProviderReference == "" {
			t.Fatalf("charged: %+v, %v", charged, err)
		}
		declined, err := p.ChargeSaved(ctx, got.Card.Token, adapters.CardChargeRequest{IntentID: uuid.New(), Reference: "auto-2-" + uuid.NewString()[:8],
			AmountMinor: s.Declines, Currency: s.Currency, PayerEmail: got.Card.Email})
		if err != nil || declined.Status != adapters.CardFailed {
			t.Fatalf("a declined charge: %+v, %v", declined, err)
		}
		if bad, err := p.ChargeSaved(ctx, "tok_nobody", adapters.CardChargeRequest{IntentID: uuid.New(), Reference: "auto-3-" + uuid.NewString()[:8],
			AmountMinor: s.Succeeds, Currency: s.Currency, PayerEmail: got.Card.Email}); err == nil && bad.Status == adapters.CardSucceeded {
			t.Fatal("a token the provider never gave was charged")
		}

		t.Run("refunds, never more than was paid", func(t *testing.T) {
			if r, err := p.Refund(ctx, charged.ProviderReference, s.Succeeds/2); err != nil || r.AmountMinor != s.Succeeds/2 {
				t.Fatalf("half: %+v, %v", r, err)
			}
			if _, err := p.Refund(ctx, charged.ProviderReference, s.Succeeds); err == nil {
				t.Fatal("refunded more than was paid")
			}
		})
	})
}

package adapters_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters/cardcontract"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/dpo"
)

const dpoTestCompany = "FAKE-DPO-COMPANY-TOKEN" //nolint:gosec // G101: a made-up test token; gitleaks:allow

func newDPO(t *testing.T) (*adapters.DPO, *dpo.Fake, *staticCards) {
	t.Helper()
	fake := dpo.New(dpoTestCompany, "5525")
	t.Cleanup(fake.Close)
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_dpo": {"company_token": dpoTestCompany, "service_type": "5525"}}}
	return adapters.NewDPO(adapters.CardConfig{BaseURL: fake.URL(), Rail: "card_dpo", Credentials: src}), fake, src
}

// TestDPO_Contract: the DPO adapter keeps the card port's contract over
// DPO's XML API (task 9.7b-2). It saves no cards.
func TestDPO_Contract(t *testing.T) {
	p, fake, _ := newDPO(t)
	cardcontract.Run(t, cardcontract.Subject{
		Provider: p,
		Pay:      func(_ *testing.T, ref string) { fake.Pay(ref) },
		Webhook:  func(_ *testing.T, ref string) adapters.CardNotification { return fake.Webhook(ref) },
		Succeeds: 100000, Declines: 100100, Pending: 100200, Currency: "KES",
	})
}

// TestDPO_Wire: what DPO is sent and how its answers are read (task
// 9.7b-2): the amount as VASPRO computed it with the fee (DPO takes a
// final amount, OQ-51), decimal text, XML escaped; DPO's page; its
// notification answered in XML; its result codes.
func TestDPO_Wire(t *testing.T) {
	ctx := context.Background()
	p, fake, src := newDPO(t)

	t.Run("the token DPO creates", func(t *testing.T) {
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "ref-dpo-1", AmountMinor: 104550,
			Currency: "KES", Description: `Invoice <VKE-INV-1> & "more"`, ReturnURL: "https://vaspro.example.test/pay/card/return/x",
			PayerEmail: "ada@example.test"})
		if err != nil || !strings.HasPrefix(c.RedirectURL, "https://secure.3gdirectpay.com/payv2.php?ID=") || c.ProviderReference == "" ||
			!strings.HasSuffix(c.RedirectURL, url.QueryEscape(c.ProviderReference)) {
			t.Fatalf("checkout %+v, %v", c, err)
		}
		in := fake.Requests[len(fake.Requests)-1]
		tx := in.Transaction
		if in.Request != "createToken" || tx.PaymentAmount != "1045.50" || tx.PaymentCurrency != "KES" || tx.CompanyRef != "ref-dpo-1" ||
			tx.CompanyRefUnique != "1" || tx.RedirectURL != "https://vaspro.example.test/pay/card/return/x" || tx.BackURL != tx.RedirectURL ||
			tx.CustomerEmail != "ada@example.test" || len(in.Services) != 1 || in.Services[0].ServiceType != "5525" ||
			in.Services[0].ServiceDescription != `Invoice <VKE-INV-1> & "more"` || in.Services[0].ServiceDate == "" {
			t.Fatalf("createToken %+v", in)
		}
		fake.Pay(c.ProviderReference)
		got, err := p.VerifyPayment(ctx, c.ProviderReference)
		if err != nil || got.Status != adapters.CardSucceeded || got.PaidMinor != 104550 || got.Currency != "KES" {
			t.Fatalf("verify %+v, %v", got, err)
		}
	})

	t.Run("outcomes", func(t *testing.T) {
		for amount, want := range map[int64]struct {
			status adapters.CardStatus
			code   string
		}{
			100100: {adapters.CardFailed, "insufficient_funds"}, 100300: {adapters.CardCancelled, "cancelled_by_payer"},
			100400: {adapters.CardFailed, "transaction_declined_3ds_authentication_failed"}, 100200: {adapters.CardPending, ""},
		} {
			c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: amount,
				Currency: "KES", ReturnURL: "https://vaspro.example.test/r", PayerEmail: "ada@example.test"})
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

	t.Run("its notification, by query or XML, answered in XML", func(t *testing.T) {
		w, err := p.ParseWebhook(ctx, fake.Webhook("TT-1"))
		if err != nil || w.ProviderReference != "TT-1" || w.Ack.ContentType != "application/xml" || !strings.Contains(string(w.Ack.Body), "<Response>OK</Response>") {
			t.Fatalf("query: %+v, %v", w, err)
		}
		body := []byte(`<?xml version="1.0" encoding="utf-8"?><API3G><Result>000</Result><TransactionToken>TT-2</TransactionToken><CompanyRef>r</CompanyRef></API3G>`)
		if w, err := p.ParseWebhook(ctx, adapters.CardNotification{Header: http.Header{}, Query: url.Values{}, Body: body}); err != nil || w.ProviderReference != "TT-2" {
			t.Fatalf("XML: %+v, %v", w, err)
		}
		if _, err := p.ParseWebhook(ctx, adapters.CardNotification{Header: http.Header{}, Query: url.Values{"TransactionToken": {strings.Repeat("x", 101)}}}); !errors.Is(err, adapters.ErrBadCardWebhook) {
			t.Fatalf("a token too long: %v", err)
		}
	})

	t.Run("refused before DPO: no service type, saving a card", func(t *testing.T) {
		n := len(fake.Requests)
		delete(src.creds["card_dpo"], "service_type")
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000,
			Currency: "KES", ReturnURL: "https://vaspro.example.test/r"}); err == nil {
			t.Fatal("no service type accepted")
		}
		src.creds["card_dpo"]["service_type"] = "5525"
		if _, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: "r", AmountMinor: 100000, Currency: "KES",
			SaveCard: true}); !errors.Is(err, adapters.ErrCardsUnsupported) {
			t.Fatalf("saving: %v", err)
		}
		if len(fake.Requests) != n {
			t.Fatal("DPO was sent a refused request")
		}
	})

	t.Run("refunds, never of an unpaid payment or more than was paid", func(t *testing.T) {
		c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 100000,
			Currency: "KES", ReturnURL: "https://vaspro.example.test/r"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Refund(ctx, c.ProviderReference, 50000); err == nil {
			t.Fatal("an unpaid payment refunded")
		}
		fake.Pay(c.ProviderReference)
		if r, err := p.Refund(ctx, c.ProviderReference, 50000); err != nil || r.AmountMinor != 50000 {
			t.Fatalf("half: %+v, %v", r, err)
		}
		if last := fake.Requests[len(fake.Requests)-1]; last.Request != "refundToken" || last.RefundAmount != "500.00" || last.TransactionToken != c.ProviderReference {
			t.Fatalf("refund sent %+v", last)
		}
		if _, err := p.Refund(ctx, c.ProviderReference, 100001); err == nil {
			t.Fatal("more than paid refunded")
		}
	})

	t.Run("DPO down, or the company token refused", func(t *testing.T) {
		fake.Down(true)
		if _, err := p.VerifyPayment(ctx, "TT-1"); !errors.Is(err, adapters.ErrCardProvider) {
			t.Fatalf("down: %v", err)
		}
		fake.Down(false)
		src.creds["card_dpo"]["company_token"] = "WRONG"
		if _, err := p.VerifyPayment(ctx, "TT-1"); !errors.Is(err, adapters.ErrCardCredentials) {
			t.Fatalf("a wrong token: %v", err)
		}
		if err := p.CheckCredentials(ctx, uuid.New()); !errors.Is(err, adapters.ErrCardCredentials) {
			t.Fatalf("checking a wrong token: %v", err)
		}
		src.creds["card_dpo"]["company_token"] = dpoTestCompany
		if err := p.CheckCredentials(ctx, uuid.New()); err != nil {
			t.Fatalf("the right token: %v", err)
		}
	})
}

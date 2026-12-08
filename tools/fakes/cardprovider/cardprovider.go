// Package cardprovider fakes a card provider behind payments' port
// (internal/payments/adapters.CardProvider, task 9.7b). Outcomes follow
// the amount's last whole digit (the amount in minor units ÷ 100): 0 and
// 5–9 succeed, 1 is declined (insufficient funds), 2 stays pending, 3 is
// cancelled by the payer, 4 fails 3-D Secure. A hosted payment stays
// pending until the test says the payer finished it (Pay).
package cardprovider

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// SignatureHeader carries the fake's webhook signature.
const SignatureHeader = "X-Fake-Card-Signature"

type payment struct {
	req      adapters.CardCheckoutRequest
	charge   *adapters.CardChargeRequest
	finished bool
	refunded int64
}

// Fake is a card provider for tests: Code is what it poses as.
type Fake struct {
	mu        sync.Mutex
	code      string
	env       environment.Environment
	saves     bool
	secret    []byte
	payments  map[string]*payment
	tokens    map[string]adapters.SavedCard
	next      int
	failWith  error
	ack       adapters.CardAck
	Checkouts []adapters.CardCheckoutRequest
	Charges   []adapters.CardChargeRequest
	Refunds   []adapters.CardRefund
}

// New is a live provider posing as code that saves cards.
func New(code string) *Fake {
	return &Fake{code: code, env: environment.Live, saves: true, secret: []byte("fake-card-webhook-secret"),
		payments: map[string]*payment{}, tokens: map[string]adapters.SavedCard{}}
}

// WithoutSavedCards makes it a provider that doesn't save cards.
func (f *Fake) WithoutSavedCards() *Fake { f.saves = false; return f }

// Sandbox makes it the sandbox's own fake, code "fake".
func (f *Fake) Sandbox() *Fake { f.code, f.env = "fake", environment.Sandbox; return f }

// WithAck makes its notifications expect ack in answer, as Pesapal's
// and DPO's do (task 9.7b-2).
func (f *Fake) WithAck(ack adapters.CardAck) *Fake { f.ack = ack; return f }

// FailWith makes every call fail, as the provider down would.
func (f *Fake) FailWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failWith = err
}

func (f *Fake) Code() string                         { return f.code }
func (f *Fake) Environment() environment.Environment { return f.env }
func (f *Fake) SavedCards() bool                     { return f.saves }

// Outcome is what an amount ends in; the providers' wire fakes
// (paystack, pesapal, dpo) follow it too.
func Outcome(amountMinor int64) (adapters.CardStatus, string) {
	switch amountMinor / 100 % 10 {
	case 1:
		return adapters.CardFailed, "insufficient_funds"
	case 2:
		return adapters.CardPending, ""
	case 3:
		return adapters.CardCancelled, "cancelled_by_payer"
	case 4:
		return adapters.CardFailed, "3ds_failed"
	}
	return adapters.CardSucceeded, ""
}

func (f *Fake) CreateHostedCheckout(_ context.Context, r adapters.CardCheckoutRequest) (adapters.CardCheckout, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return adapters.CardCheckout{}, f.failWith
	}
	if r.SaveCard && !f.saves {
		return adapters.CardCheckout{}, adapters.ErrCardsUnsupported
	}
	f.next++
	ref := fmt.Sprintf("%s_%06d", f.code, f.next)
	f.payments[ref] = &payment{req: r}
	f.Checkouts = append(f.Checkouts, r)
	return adapters.CardCheckout{RedirectURL: "https://cards.example.test/" + f.code + "/pay/" + ref, ProviderReference: ref}, nil
}

// Pay is the payer finishing the hosted page.
func (f *Fake) Pay(ref string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.payments[ref]; ok {
		p.finished = true
	}
}

// Webhook is the provider's notification about ref, signed.
func (f *Fake) Webhook(ref string) adapters.CardNotification {
	body, _ := json.Marshal(map[string]string{"reference": ref})
	h := http.Header{}
	h.Set(SignatureHeader, f.sign(body))
	return adapters.CardNotification{Header: h, Body: body}
}

func (f *Fake) sign(body []byte) string {
	m := hmac.New(sha256.New, f.secret)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (f *Fake) ParseWebhook(_ context.Context, n adapters.CardNotification) (adapters.CardWebhook, error) {
	want, err := hex.DecodeString(n.Header.Get(SignatureHeader))
	if err != nil || !hmac.Equal(want, hexBytes(f.sign(n.Body))) {
		return adapters.CardWebhook{}, adapters.ErrBadCardWebhook
	}
	var b struct {
		Reference string `json:"reference"`
	}
	if err := json.Unmarshal(n.Body, &b); err != nil || b.Reference == "" {
		return adapters.CardWebhook{}, adapters.ErrBadCardWebhook
	}
	return adapters.CardWebhook{ProviderReference: b.Reference, Ack: f.ack}, nil
}

func hexBytes(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func (f *Fake) VerifyPayment(_ context.Context, ref string) (adapters.CardPayment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return adapters.CardPayment{}, f.failWith
	}
	p, ok := f.payments[ref]
	if !ok {
		return adapters.CardPayment{}, fmt.Errorf("%w: no payment %s", adapters.ErrCardProvider, ref)
	}
	if p.charge != nil {
		return f.result(ref, p.charge.AmountMinor, p.charge.Currency, false, ""), nil
	}
	if !p.finished {
		return adapters.CardPayment{ProviderReference: ref, Status: adapters.CardPending, Currency: p.req.Currency}, nil
	}
	return f.result(ref, p.req.AmountMinor, p.req.Currency, p.req.SaveCard, p.req.PayerEmail), nil
}

func (f *Fake) result(ref string, amount int64, currency string, save bool, email string) adapters.CardPayment {
	status, code := Outcome(amount)
	out := adapters.CardPayment{ProviderReference: ref, Status: status, Currency: currency, FailureCode: code}
	if status == adapters.CardSucceeded {
		out.PaidMinor = amount
		if save {
			card := adapters.SavedCard{Token: "tok_" + ref, Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2030, Email: email}
			f.tokens[card.Token] = card
			out.Card = &card
		}
	}
	return out
}

func (f *Fake) ChargeSaved(_ context.Context, token string, r adapters.CardChargeRequest) (adapters.CardPayment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return adapters.CardPayment{}, f.failWith
	}
	if !f.saves {
		return adapters.CardPayment{}, adapters.ErrCardsUnsupported
	}
	f.next++
	ref := fmt.Sprintf("%s_%06d", f.code, f.next)
	f.Charges = append(f.Charges, r)
	if _, ok := f.tokens[token]; !ok {
		return adapters.CardPayment{ProviderReference: ref, Status: adapters.CardFailed, Currency: r.Currency, FailureCode: "card_not_found"}, nil
	}
	charge := r
	f.payments[ref] = &payment{charge: &charge, finished: true}
	return f.result(ref, r.AmountMinor, r.Currency, false, ""), nil
}

func (f *Fake) Refund(_ context.Context, ref string, amountMinor int64) (adapters.CardRefund, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return adapters.CardRefund{}, f.failWith
	}
	p, ok := f.payments[ref]
	if !ok {
		return adapters.CardRefund{}, fmt.Errorf("%w: no payment %s", adapters.ErrCardProvider, ref)
	}
	paid := p.req.AmountMinor
	if p.charge != nil {
		paid = p.charge.AmountMinor
	}
	if amountMinor <= 0 || p.refunded+amountMinor > paid {
		return adapters.CardRefund{}, errors.New("cardprovider: more than the payment")
	}
	p.refunded += amountMinor
	r := adapters.CardRefund{ProviderReference: ref, AmountMinor: amountMinor}
	f.Refunds = append(f.Refunds, r)
	return r, nil
}

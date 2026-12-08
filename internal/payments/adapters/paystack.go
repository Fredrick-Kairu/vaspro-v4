package adapters

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// Paystack is the card port over Paystack's API (task 9.7b-2, OQ-45):
// a hosted checkout (transaction/initialize), verification
// (transaction/verify), saved cards charged by authorization code
// (charge_authorization), refunds, and webhooks signed with HMAC-SHA512
// of the body under the secret key. Amounts are in the currency's
// subunit. Built from Paystack's documentation: provisional until a
// sandbox exchange is captured.
//
// Fees (OQ-51): with "pass fees to customers" on, Paystack adds its fee
// at checkout; requested_amount, the amount VASPRO asked for, is what
// VASPRO receives (your answer of 7 Dec), never the amount with the fee.
type Paystack struct{ cfg CardConfig }

// NewPaystack is Paystack's adapter.
func NewPaystack(cfg CardConfig) *Paystack { return &Paystack{cfg: cfg} }

func (p *Paystack) Code() string                         { return "paystack" }
func (p *Paystack) Environment() environment.Environment { return environment.Live }
func (p *Paystack) SavedCards() bool                     { return true }

// paystackSignatureHeader is where Paystack signs its webhooks.
const paystackSignatureHeader = "X-Paystack-Signature"

// paystackAnswer is Paystack's envelope.
type paystackAnswer struct {
	Status  bool            `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// paystackTxn is a transaction as verify and charge_authorization answer.
type paystackTxn struct {
	Reference       string `json:"reference"`
	Status          string `json:"status"`
	GatewayResponse string `json:"gateway_response"`
	Amount          int64  `json:"amount"`
	RequestedAmount int64  `json:"requested_amount"`
	Currency        string `json:"currency"`
	Customer        struct {
		Email string `json:"email"`
	} `json:"customer"`
	Metadata      json.RawMessage `json:"metadata"`
	Authorization *struct {
		AuthorizationCode string `json:"authorization_code"`
		CardType          string `json:"card_type"`
		Last4             string `json:"last4"`
		ExpMonth          string `json:"exp_month"`
		ExpYear           string `json:"exp_year"`
		Channel           string `json:"channel"`
		Reusable          bool   `json:"reusable"`
	} `json:"authorization"`
}

func (p *Paystack) secret(ctx context.Context, account uuid.UUID) (string, error) {
	creds, err := p.cfg.credentials(ctx, account, "secret_key")
	if err != nil {
		return "", err
	}
	return creds["secret_key"], nil
}

// call sends a JSON request with the account's secret key and reads the
// envelope: a refused key is ErrCardCredentials; any other refusal is
// returned with Paystack's message as a *PaystackRefusal.
func (p *Paystack) call(ctx context.Context, account uuid.UUID, method, path string, in any) (paystackAnswer, error) {
	key, err := p.secret(ctx, account)
	if err != nil {
		return paystackAnswer{}, err
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return paystackAnswer{}, err
		}
	}
	status, raw, err := p.cfg.send(ctx, method, path, "application/json", body, map[string]string{"Authorization": "Bearer " + key})
	if err != nil {
		return paystackAnswer{}, err
	}
	var out paystackAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		return paystackAnswer{}, fmt.Errorf("%w: paystack answered %d with no envelope", ErrCardProvider, status)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return out, fmt.Errorf("%w: paystack", ErrCardCredentials)
	case status >= 300 || !out.Status:
		return out, &PaystackRefusal{Status: status, Message: out.Message}
	}
	return out, nil
}

// PaystackRefusal is Paystack refusing a request (an unknown reference,
// a duplicate, an amount over what's refundable ...).
type PaystackRefusal struct {
	Status  int
	Message string
}

func (e *PaystackRefusal) Error() string {
	return fmt.Sprintf("adapters: paystack refused the request (%d): %s", e.Status, e.Message)
}

func (p *Paystack) CreateHostedCheckout(ctx context.Context, r CardCheckoutRequest) (CardCheckout, error) {
	if r.PayerEmail == "" || r.Reference == "" || r.AmountMinor <= 0 || r.Currency == "" {
		return CardCheckout{}, errors.New("adapters: paystack needs the payer's email, a reference, an amount and a currency")
	}
	ans, err := p.call(ctx, uuid.Nil, http.MethodPost, "/transaction/initialize", map[string]any{
		"email": r.PayerEmail, "amount": r.AmountMinor, "currency": r.Currency, "reference": r.Reference,
		"callback_url": r.ReturnURL, "channels": []string{"card"},
		"metadata": map[string]any{"intent_id": r.IntentID.String(), "save_card": r.SaveCard},
	})
	if err != nil {
		return CardCheckout{}, fmt.Errorf("adapters: paystack checkout: %w", err)
	}
	var d struct {
		AuthorizationURL string `json:"authorization_url"`
		Reference        string `json:"reference"`
	}
	if err := json.Unmarshal(ans.Data, &d); err != nil || !strings.HasPrefix(d.AuthorizationURL, "https://") || d.Reference == "" {
		return CardCheckout{}, fmt.Errorf("%w: paystack's checkout answer has no https page or reference", ErrCardProvider)
	}
	return CardCheckout{RedirectURL: d.AuthorizationURL, ProviderReference: d.Reference}, nil
}

func (p *Paystack) VerifyPayment(ctx context.Context, ref string) (CardPayment, error) {
	ans, err := p.call(ctx, uuid.Nil, http.MethodGet, "/transaction/verify/"+url.PathEscape(ref), nil)
	if err != nil {
		return CardPayment{}, fmt.Errorf("adapters: paystack verify: %w", err)
	}
	return paystackPayment(ans.Data, true)
}

// paystackPayment reads a transaction. A card is returned only when the
// payment asked to save it (the payer's consent travels in the
// metadata) and Paystack says the authorization is reusable.
func paystackPayment(data json.RawMessage, wantCard bool) (CardPayment, error) {
	var t paystackTxn
	if err := json.Unmarshal(data, &t); err != nil || t.Reference == "" {
		return CardPayment{}, fmt.Errorf("%w: paystack's transaction can't be read", ErrCardProvider)
	}
	out := CardPayment{ProviderReference: t.Reference, Currency: t.Currency}
	switch t.Status {
	case "success":
		out.Status = CardSucceeded
		out.PaidMinor = t.RequestedAmount
		if out.PaidMinor == 0 {
			out.PaidMinor = t.Amount
		}
	case "failed":
		out.Status, out.FailureCode = CardFailed, failureCode(t.GatewayResponse)
	case "reversed":
		out.Status, out.FailureCode = CardFailed, "reversed"
	case "abandoned":
		// Abandoned is both "not paid yet" and "the payer gave up";
		// only a stated cancellation ends it, else the sweep does.
		if strings.Contains(strings.ToLower(t.GatewayResponse), "cancel") {
			out.Status, out.FailureCode = CardCancelled, "cancelled_by_payer"
		} else {
			out.Status = CardPending
		}
	default: // ongoing, pending, processing, queued, send_pin, send_otp ...
		out.Status = CardPending
	}
	if out.Status != CardSucceeded || !wantCard {
		return out, nil
	}
	var meta struct {
		SaveCard bool `json:"save_card"`
	}
	_ = json.Unmarshal(t.Metadata, &meta)
	a := t.Authorization
	if !meta.SaveCard || a == nil || !a.Reusable || a.Channel != "card" || a.AuthorizationCode == "" {
		return out, nil
	}
	month, err1 := strconv.Atoi(strings.TrimSpace(a.ExpMonth))
	year, err2 := strconv.Atoi(strings.TrimSpace(a.ExpYear))
	last4 := strings.TrimSpace(a.Last4)
	if err1 != nil || err2 != nil || month < 1 || month > 12 || len(last4) != 4 {
		return out, nil // paid, but not a card that can be saved
	}
	brand := strings.ToLower(strings.TrimSpace(a.CardType))
	if brand == "" {
		brand = "card"
	}
	out.Card = &SavedCard{Token: a.AuthorizationCode, Brand: brand, Last4: last4, ExpMonth: month, ExpYear: year, Email: t.Customer.Email}
	return out, nil
}

func (p *Paystack) ParseWebhook(ctx context.Context, n CardNotification) (CardWebhook, error) {
	key, err := p.secret(ctx, uuid.Nil)
	if err != nil {
		return CardWebhook{}, err
	}
	got, err := hex.DecodeString(n.Header.Get(paystackSignatureHeader))
	m := hmac.New(sha512.New, []byte(key))
	m.Write(n.Body)
	if err != nil || len(got) == 0 || !hmac.Equal(got, m.Sum(nil)) {
		return CardWebhook{}, ErrBadCardWebhook
	}
	var b struct {
		Event string `json:"event"`
		Data  struct {
			Reference string `json:"reference"`
		} `json:"data"`
	}
	if err := json.Unmarshal(n.Body, &b); err != nil || b.Data.Reference == "" {
		return CardWebhook{}, ErrBadCardWebhook
	}
	return CardWebhook{ProviderReference: b.Data.Reference}, nil
}

func (p *Paystack) ChargeSaved(ctx context.Context, token string, r CardChargeRequest) (CardPayment, error) {
	if r.PayerEmail == "" || r.Reference == "" || r.AmountMinor <= 0 {
		return CardPayment{}, errors.New("adapters: paystack needs the card's email, a reference and an amount")
	}
	ans, err := p.call(ctx, uuid.Nil, http.MethodPost, "/transaction/charge_authorization", map[string]any{
		"authorization_code": token, "email": r.PayerEmail, "amount": r.AmountMinor, "currency": r.Currency,
		"reference": r.Reference, "metadata": map[string]any{"intent_id": r.IntentID.String()},
	})
	var refused *PaystackRefusal
	if errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 {
		// Paystack refused the charge itself (an authorization it
		// doesn't know, or not reusable): a declined charge.
		return CardPayment{ProviderReference: r.Reference, Status: CardFailed, Currency: r.Currency, FailureCode: "charge_refused"}, nil
	}
	if err != nil {
		return CardPayment{}, fmt.Errorf("adapters: paystack charge: %w", err)
	}
	return paystackPayment(ans.Data, false)
}

func (p *Paystack) Refund(ctx context.Context, ref string, amountMinor int64) (CardRefund, error) {
	if amountMinor <= 0 {
		return CardRefund{}, errors.New("adapters: a refund must be more than 0")
	}
	ans, err := p.call(ctx, uuid.Nil, http.MethodPost, "/refund", map[string]any{"transaction": ref, "amount": amountMinor})
	if err != nil {
		return CardRefund{}, fmt.Errorf("adapters: paystack refund: %w", err)
	}
	var d struct {
		Amount int64 `json:"amount"`
	}
	if err := json.Unmarshal(ans.Data, &d); err != nil || d.Amount != amountMinor {
		return CardRefund{}, fmt.Errorf("%w: paystack's refund answer doesn't match", ErrCardProvider)
	}
	return CardRefund{ProviderReference: ref, AmountMinor: d.Amount}, nil
}

// CheckCredentials reads the account's balance, a harmless call that
// only a working secret key can make.
func (p *Paystack) CheckCredentials(ctx context.Context, account uuid.UUID) error {
	if _, err := p.call(ctx, account, http.MethodGet, "/balance", nil); err != nil {
		return fmt.Errorf("adapters: paystack: %w", err)
	}
	return nil
}

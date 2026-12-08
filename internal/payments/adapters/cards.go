package adapters

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// Card payments (task 9.7b, OQ-45/OQ-51). Cards are taken only on the
// provider's hosted page or by redirect: no card number, CVV or expiry
// ever reaches VASPRO. A payment is applied only once VASPRO has asked
// the provider itself (VerifyPayment), never on a redirect or a webhook
// alone; a webhook only says which payment to ask about.

var (
	// ErrBadCardWebhook: a webhook whose signature doesn't verify, or
	// that doesn't name a payment.
	ErrBadCardWebhook = errors.New("adapters: card webhook refused")
	// ErrCardsUnsupported: the provider doesn't save cards.
	ErrCardsUnsupported = errors.New("adapters: the card provider doesn't save cards")
	// ErrCardProvider: the provider couldn't be reached or refused the
	// request itself (not a declined card).
	ErrCardProvider = errors.New("adapters: the card provider is unavailable")
)

// CardStatus is where a card payment stands at the provider.
type CardStatus string

const (
	CardPending   CardStatus = "pending"
	CardSucceeded CardStatus = "succeeded"
	CardFailed    CardStatus = "failed"
	CardCancelled CardStatus = "cancelled"
)

// CardCheckoutRequest is a customer-initiated card payment on the
// provider's hosted page.
type CardCheckoutRequest struct {
	IntentID uuid.UUID
	// Reference is VASPRO's reference the provider echoes back.
	Reference string
	// AmountMinor is what the payer is asked for: the base amount plus
	// the fee VASPRO adds where the provider doesn't (OQ-51).
	AmountMinor int64
	Currency    string
	Description string
	// ReturnURL is where the provider sends the payer back; CallbackURL
	// where it posts its notifications.
	ReturnURL   string
	CallbackURL string
	// SaveCard asks the provider for a reusable token, with the payer's
	// consent and 3-D Secure on this first payment.
	SaveCard bool
	// PayerEmail is the payer's email, which providers ask for (task
	// 9.7b-2: the signed-in user's, or the invoice's billing email).
	PayerEmail string
}

// CardCheckout is a hosted payment: where to send the payer, and the
// provider's reference for it.
type CardCheckout struct {
	RedirectURL       string
	ProviderReference string
}

// SavedCard is what a provider gives back for a card it saved: its
// reusable token (sealed by payments) and what's needed to show it.
type SavedCard struct {
	Token    string
	Brand    string
	Last4    string
	ExpMonth int
	ExpYear  int
	// Email is the customer the provider saved it under, which a
	// merchant-initiated charge must name again (Paystack's).
	Email string
}

// CardPayment is a payment as the provider reports it when asked.
type CardPayment struct {
	ProviderReference string
	Status            CardStatus
	// PaidMinor is what VASPRO receives for it, in the payment's
	// currency: a fee the provider adds itself at checkout isn't in it.
	PaidMinor int64
	Currency  string
	// FailureCode is the provider's reason, for the record (never shown
	// as is to the payer).
	FailureCode string
	// Card is set when the payment saved a card.
	Card *SavedCard
}

// CardChargeRequest is a merchant-initiated charge of a saved card.
type CardChargeRequest struct {
	IntentID    uuid.UUID
	Reference   string
	AmountMinor int64
	Currency    string
	// PayerEmail is the email the card was saved under.
	PayerEmail string
}

// CardRefund is a refund the provider accepted.
type CardRefund struct {
	ProviderReference string
	AmountMinor       int64
}

// CardNotification is a provider's notification as it arrived: its
// headers, query and raw body (a signature covers the exact bytes).
type CardNotification struct {
	Header http.Header
	Query  url.Values
	Body   []byte
}

// CardAck is the answer a provider expects to its notification; empty
// is a plain 200 "OK".
type CardAck struct {
	ContentType string
	Body        []byte
}

// CardWebhook is a notification read: the payment it is about, and the
// answer the provider expects.
type CardWebhook struct {
	ProviderReference string
	Ack               CardAck
}

// CardProvider is one card provider behind one port (DPO, Pesapal,
// Paystack, or a fake), chosen by configuration.
type CardProvider interface {
	// Code is the provider's code in the pack and in card_payment_methods.
	Code() string
	// Environment is the one environment the provider serves: a real
	// provider live only, the fake sandbox only (8.2a's rule).
	Environment() environment.Environment
	// SavedCards says whether it saves cards for merchant-initiated
	// charges.
	SavedCards() bool
	CreateHostedCheckout(ctx context.Context, r CardCheckoutRequest) (CardCheckout, error)
	// VerifyPayment asks the provider about a payment: what is applied.
	VerifyPayment(ctx context.Context, providerReference string) (CardPayment, error)
	// ParseWebhook checks a notification's signature, where the provider
	// signs, and returns the payment it is about. Where the provider
	// doesn't sign (Pesapal, DPO), it only says which payment to ask
	// about: nothing is applied until VerifyPayment answers.
	ParseWebhook(ctx context.Context, n CardNotification) (CardWebhook, error)
	// ChargeSaved charges a saved card, merchant-initiated (auto-pay).
	ChargeSaved(ctx context.Context, token string, r CardChargeRequest) (CardPayment, error)
	// Refund gives back up to a payment's amount (Phase 13's pay-backs).
	Refund(ctx context.Context, providerReference string, amountMinor int64) (CardRefund, error)
}

// CheckCardProvider is the registry's guard (8.2a's rule): a provider
// is used only for money of the environment it serves, so the sandbox's
// fake never takes live money and a real provider never sandbox money.
// Anything else wraps environment.ErrWrong.
func CheckCardProvider(p CardProvider, env environment.Environment) error {
	if err := environment.Check(p.Environment(), env); err != nil {
		return fmt.Errorf("adapters: card provider %s: %w", p.Code(), err)
	}
	return nil
}

// CardCredentials are a card merchant account's credentials by kind
// (secret_key; consumer_key, consumer_secret, ipn_id; company_token,
// service_type), decrypted at call time and never logged.
type CardCredentials map[string]string

// CardCredentialSource decrypts a card merchant account's credentials
// (data model §7: decrypted only for the adapter's call). A nil account
// is the rail's active one.
type CardCredentialSource interface {
	CardCredentials(ctx context.Context, rail string, railAccountID uuid.UUID) (CardCredentials, error)
}

// CardCredentialChecker proves an account's credentials with a harmless
// call before it goes active (the ops CLI's verify-rail-account).
type CardCredentialChecker interface {
	CheckCredentials(ctx context.Context, railAccountID uuid.UUID) error
}

// CardNotificationRegistrar registers VASPRO's notification URL with a
// provider that needs it registered (Pesapal's IPN), returning the ID
// its orders must name.
type CardNotificationRegistrar interface {
	RegisterNotifications(ctx context.Context, railAccountID uuid.UUID, notificationURL string) (string, error)
}

// ErrCardCredentials: the provider refused the credentials.
var ErrCardCredentials = errors.New("adapters: the card provider refused the credentials")

// currencyExponents are the decimals a currency's amounts have, for the
// providers that take decimal amounts (Pesapal, DPO): never a float.
var currencyExponents = map[string]int{"KES": 2, "TZS": 2, "UGX": 0, "USD": 2}

// decimalAmount writes minor units as the currency's decimal text.
func decimalAmount(minor int64, currency string) (string, error) {
	exp, ok := currencyExponents[currency]
	if !ok {
		return "", fmt.Errorf("adapters: no decimals known for %q", currency)
	}
	if minor < 0 {
		return "", fmt.Errorf("adapters: a negative amount")
	}
	if exp == 0 {
		return strconv.FormatInt(minor, 10), nil
	}
	s := strconv.FormatInt(minor, 10)
	for len(s) <= exp {
		s = "0" + s
	}
	return s[:len(s)-exp] + "." + s[len(s)-exp:], nil
}

// minorAmount reads a decimal amount ("1045", "1045.5", "1,045.00") as
// the currency's minor units; more decimals than it has is refused.
func minorAmount(s, currency string) (int64, error) {
	exp, ok := currencyExponents[currency]
	if !ok {
		return 0, fmt.Errorf("adapters: no decimals known for %q", currency)
	}
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	whole, frac, _ := strings.Cut(s, ".")
	frac = strings.TrimRight(frac, "0")
	if whole == "" || len(frac) > exp || strings.ContainsAny(whole+frac, "+-") {
		return 0, fmt.Errorf("adapters: amount %q", s)
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("adapters: amount %q", s)
	}
	f := int64(0)
	if frac != "" {
		if f, err = strconv.ParseInt((frac + strings.Repeat("0", exp))[:exp], 10, 64); err != nil {
			return 0, fmt.Errorf("adapters: amount %q", s)
		}
	}
	scale := int64(1)
	for range exp {
		scale *= 10
	}
	if w > (1<<62)/scale {
		return 0, fmt.Errorf("adapters: amount %q", s)
	}
	return w*scale + f, nil
}

// failureCode turns a provider's reason into a stable code for the
// record: insufficient funds and the payer cancelling are told apart,
// as payments maps them to their own catalogue codes.
func failureCode(reason string) string {
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "insufficient"):
		return "insufficient_funds"
	case strings.Contains(r, "cancel"):
		return "cancelled_by_payer"
	}
	var b strings.Builder
	for _, c := range r {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "_"):
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	out := strings.TrimSuffix(b.String(), "_")
	if out == "" {
		return "declined"
	}
	return out
}

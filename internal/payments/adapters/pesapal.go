package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// Pesapal is the card port over Pesapal's API 3.0 (task 9.7b-2, OQ-45):
// a bearer token from Auth/RequestToken (valid five minutes), orders on
// its hosted page (SubmitOrderRequest, naming the registered IPN),
// GetTransactionStatus, and RefundRequest by the payment's confirmation
// code. Amounts are decimal numbers, written from minor units as text,
// never floats. Its IPN isn't signed: it only names an order to ask
// about, and is answered with the JSON Pesapal expects. Pesapal's API
// has no merchant-initiated charge of a saved card, so it saves none
// (your answer of 7 Dec). Built from Pesapal's documentation:
// provisional until a sandbox exchange is captured.
type Pesapal struct {
	cfg    CardConfig
	mu     sync.Mutex
	tokens map[string]pesapalToken
	now    func() time.Time
}

type pesapalToken struct {
	value string
	until time.Time
}

// pesapalTokenLife is how long a token is reused: Pesapal's last five
// minutes; a minute is left for calls in flight.
const pesapalTokenLife = 4 * time.Minute

// NewPesapal is Pesapal's adapter.
func NewPesapal(cfg CardConfig) *Pesapal {
	return &Pesapal{cfg: cfg, tokens: map[string]pesapalToken{}, now: time.Now}
}

func (p *Pesapal) Code() string                         { return "pesapal" }
func (p *Pesapal) Environment() environment.Environment { return environment.Live }
func (p *Pesapal) SavedCards() bool                     { return false }

// pesapalError is the error object Pesapal puts in its answers.
type pesapalError struct {
	ErrorType *string `json:"error_type"`
	Code      *string `json:"code"`
	Message   *string `json:"message"`
}

func (e *pesapalError) present() bool { return e != nil && e.Code != nil && *e.Code != "" }

func (e *pesapalError) text() string {
	if e == nil || e.Message == nil {
		return "unknown"
	}
	return *e.Message
}

// keyOf identifies a token by the keys it was issued for, never by the
// keys themselves.
func keyOf(creds CardCredentials) string {
	h := sha256.Sum256([]byte(creds["consumer_key"] + "\x00" + creds["consumer_secret"]))
	return hex.EncodeToString(h[:])
}

func (p *Pesapal) fetchToken(ctx context.Context, creds CardCredentials) (string, error) {
	body, _ := json.Marshal(map[string]string{"consumer_key": creds["consumer_key"], "consumer_secret": creds["consumer_secret"]})
	status, raw, err := p.cfg.send(ctx, http.MethodPost, "/api/Auth/RequestToken", "application/json", body, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Token string        `json:"token"`
		Error *pesapalError `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if status == http.StatusUnauthorized || status == http.StatusForbidden || out.Error.present() || out.Token == "" {
		return "", fmt.Errorf("%w: pesapal: %s", ErrCardCredentials, out.Error.text())
	}
	return out.Token, nil
}

func (p *Pesapal) token(ctx context.Context, creds CardCredentials, fresh bool) (string, error) {
	key := keyOf(creds)
	p.mu.Lock()
	t, ok := p.tokens[key]
	p.mu.Unlock()
	if ok && !fresh && p.now().Before(t.until) {
		return t.value, nil
	}
	value, err := p.fetchToken(ctx, creds)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	p.tokens[key] = pesapalToken{value: value, until: p.now().Add(pesapalTokenLife)}
	p.mu.Unlock()
	return value, nil
}

// call sends a request with a token, fetching one again once if
// Pesapal refuses it, and decodes the answer (numbers kept as text).
func (p *Pesapal) call(ctx context.Context, account uuid.UUID, method, path string, in any, out any, kinds ...string) (CardCredentials, error) {
	creds, err := p.cfg.credentials(ctx, account, append([]string{"consumer_key", "consumer_secret"}, kinds...)...)
	if err != nil {
		return nil, err
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		token, err := p.token(ctx, creds, attempt > 0)
		if err != nil {
			return nil, err
		}
		status, raw, err := p.cfg.send(ctx, method, path, "application/json", body, map[string]string{"Authorization": "Bearer " + token})
		if err != nil {
			return nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, fmt.Errorf("%w: pesapal refused its own token", ErrCardCredentials)
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return nil, fmt.Errorf("%w: pesapal answered %d with nothing readable", ErrCardProvider, status)
		}
		return creds, nil
	}
}

func (p *Pesapal) CreateHostedCheckout(ctx context.Context, r CardCheckoutRequest) (CardCheckout, error) {
	if r.SaveCard {
		return CardCheckout{}, ErrCardsUnsupported
	}
	if r.PayerEmail == "" || r.Reference == "" || len(r.Reference) > 50 || r.AmountMinor <= 0 {
		return CardCheckout{}, errors.New("adapters: pesapal needs the payer's email, a reference of at most 50 characters and an amount")
	}
	amount, err := decimalAmount(r.AmountMinor, r.Currency)
	if err != nil {
		return CardCheckout{}, err
	}
	desc := r.Description
	if desc == "" {
		desc = "VASPRO payment"
	}
	if len(desc) > 100 {
		desc = strings.TrimSpace(desc[:100])
	}
	creds, err := p.cfg.credentials(ctx, uuid.Nil, "ipn_id")
	if err != nil {
		return CardCheckout{}, err
	}
	var out struct {
		OrderTrackingID string        `json:"order_tracking_id"`
		RedirectURL     string        `json:"redirect_url"`
		Error           *pesapalError `json:"error"`
	}
	if _, err := p.call(ctx, uuid.Nil, http.MethodPost, "/api/Transactions/SubmitOrderRequest", map[string]any{
		"id": r.Reference, "currency": r.Currency, "amount": json.Number(amount), "description": desc,
		"callback_url": r.ReturnURL, "notification_id": creds["ipn_id"],
		"billing_address": map[string]any{"email_address": r.PayerEmail},
	}, &out, "ipn_id"); err != nil {
		return CardCheckout{}, fmt.Errorf("adapters: pesapal order: %w", err)
	}
	if out.Error.present() {
		return CardCheckout{}, fmt.Errorf("%w: pesapal refused the order: %s", ErrCardProvider, out.Error.text())
	}
	if out.OrderTrackingID == "" || !strings.HasPrefix(out.RedirectURL, "https://") {
		return CardCheckout{}, fmt.Errorf("%w: pesapal's order answer has no https page or tracking ID", ErrCardProvider)
	}
	return CardCheckout{RedirectURL: out.RedirectURL, ProviderReference: out.OrderTrackingID}, nil
}

// pesapalStatus is GetTransactionStatus's answer.
type pesapalStatus struct {
	Amount           json.Number   `json:"amount"`
	ConfirmationCode string        `json:"confirmation_code"`
	StatusDesc       string        `json:"payment_status_description"`
	Description      string        `json:"description"`
	Message          string        `json:"message"`
	StatusCode       json.Number   `json:"status_code"`
	Currency         string        `json:"currency"`
	Error            *pesapalError `json:"error"`
}

func (p *Pesapal) status(ctx context.Context, tracking string) (pesapalStatus, error) {
	var out pesapalStatus
	if _, err := p.call(ctx, uuid.Nil, http.MethodGet, "/api/Transactions/GetTransactionStatus?orderTrackingId="+url.QueryEscape(tracking), nil, &out); err != nil {
		return pesapalStatus{}, fmt.Errorf("adapters: pesapal status: %w", err)
	}
	if out.Error.present() {
		return pesapalStatus{}, fmt.Errorf("%w: pesapal: %s", ErrCardProvider, out.Error.text())
	}
	return out, nil
}

func (p *Pesapal) VerifyPayment(ctx context.Context, tracking string) (CardPayment, error) {
	s, err := p.status(ctx, tracking)
	if err != nil {
		return CardPayment{}, err
	}
	out := CardPayment{ProviderReference: tracking, Currency: s.Currency}
	reason := s.Description
	if reason == "" {
		reason = s.Message
	}
	switch s.StatusCode.String() {
	case "1": // COMPLETED
		paid, err := minorAmount(s.Amount.String(), s.Currency)
		if err != nil {
			return CardPayment{}, fmt.Errorf("%w: pesapal's amount: %w", ErrCardProvider, err)
		}
		out.Status, out.PaidMinor = CardSucceeded, paid
	case "2": // FAILED
		out.Status, out.FailureCode = CardFailed, failureCode(reason)
		if out.FailureCode == "cancelled_by_payer" {
			out.Status = CardCancelled
		}
	case "3": // REVERSED
		out.Status, out.FailureCode = CardFailed, "reversed"
	default: // 0, INVALID: not paid yet
		out.Status = CardPending
	}
	return out, nil
}

// ParseWebhook reads Pesapal's IPN, by GET (the query) or POST (JSON):
// unsigned, so it only names the order to ask about.
func (p *Pesapal) ParseWebhook(_ context.Context, n CardNotification) (CardWebhook, error) {
	var ipn struct {
		OrderTrackingID        string `json:"OrderTrackingId"`
		OrderNotificationType  string `json:"OrderNotificationType"`
		OrderMerchantReference string `json:"OrderMerchantReference"`
	}
	if n.Query.Get("OrderTrackingId") != "" {
		ipn.OrderTrackingID, ipn.OrderNotificationType, ipn.OrderMerchantReference =
			n.Query.Get("OrderTrackingId"), n.Query.Get("OrderNotificationType"), n.Query.Get("OrderMerchantReference")
	} else if err := json.Unmarshal(n.Body, &ipn); err != nil {
		return CardWebhook{}, ErrBadCardWebhook
	}
	if ipn.OrderTrackingID == "" || len(ipn.OrderTrackingID) > 100 || ipn.OrderNotificationType != "IPNCHANGE" {
		return CardWebhook{}, ErrBadCardWebhook
	}
	ack, _ := json.Marshal(map[string]any{"orderNotificationType": ipn.OrderNotificationType, "orderTrackingId": ipn.OrderTrackingID,
		"orderMerchantReference": ipn.OrderMerchantReference, "status": 200})
	return CardWebhook{ProviderReference: ipn.OrderTrackingID, Ack: CardAck{ContentType: "application/json", Body: ack}}, nil
}

func (p *Pesapal) ChargeSaved(context.Context, string, CardChargeRequest) (CardPayment, error) {
	return CardPayment{}, ErrCardsUnsupported
}

// Refund refunds by the payment's confirmation code, which Pesapal's
// status gives once the payment completed.
func (p *Pesapal) Refund(ctx context.Context, tracking string, amountMinor int64) (CardRefund, error) {
	s, err := p.status(ctx, tracking)
	if err != nil {
		return CardRefund{}, err
	}
	if s.StatusCode.String() != "1" || s.ConfirmationCode == "" {
		return CardRefund{}, errors.New("adapters: pesapal: only a completed payment is refunded")
	}
	paid, err := minorAmount(s.Amount.String(), s.Currency)
	if err != nil {
		return CardRefund{}, err
	}
	if amountMinor <= 0 || amountMinor > paid {
		return CardRefund{}, errors.New("adapters: pesapal: a refund must be more than 0 and at most what was paid")
	}
	amount, err := decimalAmount(amountMinor, s.Currency)
	if err != nil {
		return CardRefund{}, err
	}
	var out struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if _, err := p.call(ctx, uuid.Nil, http.MethodPost, "/api/Transactions/RefundRequest", map[string]any{
		"confirmation_code": s.ConfirmationCode, "amount": amount, "username": "VASPRO", "remarks": "Refund",
	}, &out); err != nil {
		return CardRefund{}, fmt.Errorf("adapters: pesapal refund: %w", err)
	}
	if out.Status != "200" {
		return CardRefund{}, fmt.Errorf("adapters: pesapal refused the refund: %s", out.Message)
	}
	return CardRefund{ProviderReference: tracking, AmountMinor: amountMinor}, nil
}

// RegisterNotifications registers VASPRO's IPN URL (notified by POST)
// and returns the ID orders name (task 9.7b-2's ops command).
func (p *Pesapal) RegisterNotifications(ctx context.Context, account uuid.UUID, notificationURL string) (string, error) {
	var out struct {
		IPNID string        `json:"ipn_id"`
		Error *pesapalError `json:"error"`
	}
	if _, err := p.call(ctx, account, http.MethodPost, "/api/URLSetup/RegisterIPN",
		map[string]any{"url": notificationURL, "ipn_notification_type": "POST"}, &out); err != nil {
		return "", fmt.Errorf("adapters: pesapal IPN: %w", err)
	}
	if out.Error.present() || out.IPNID == "" {
		return "", fmt.Errorf("%w: pesapal refused the IPN URL: %s", ErrCardProvider, out.Error.text())
	}
	return out.IPNID, nil
}

// CheckCredentials asks for a token, never a cached one.
func (p *Pesapal) CheckCredentials(ctx context.Context, account uuid.UUID) error {
	creds, err := p.cfg.credentials(ctx, account, "consumer_key", "consumer_secret")
	if err != nil {
		return err
	}
	_, err = p.fetchToken(ctx, creds)
	return err
}

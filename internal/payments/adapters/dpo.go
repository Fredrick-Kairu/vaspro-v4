package adapters

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
)

// DPO is the card port over DPO Pay's (3G Direct Pay's) XML API v6
// (task 9.7b-2, OQ-45): createToken for a hosted payment on DPO's page,
// verifyToken, and refundToken. DPO takes the final amount, so the fee
// VASPRO adds from the pack is already in it (OQ-51). Its notifications
// aren't signed: they only name a transaction token to verify, and are
// answered with the XML DPO expects. Recurring charges of a saved card
// need DPO to enable them on the account, so it saves none for now
// (your answer of 7 Dec). Built from DPO's documentation: provisional
// until a sandbox exchange is captured.
type DPO struct {
	cfg CardConfig
	// PageURL is DPO's payment page; the token goes in its ID.
	PageURL string
	now     func() time.Time
}

// dpoPageURL is DPO's hosted payment page.
const dpoPageURL = "https://secure.3gdirectpay.com/payv2.php"

// NewDPO is DPO's adapter.
func NewDPO(cfg CardConfig) *DPO { return &DPO{cfg: cfg, PageURL: dpoPageURL, now: time.Now} }

func (d *DPO) Code() string                         { return "dpo" }
func (d *DPO) Environment() environment.Environment { return environment.Live }
func (d *DPO) SavedCards() bool                     { return false }

// dpoAnswer is DPO's answer, the fields the adapter reads.
type dpoAnswer struct {
	Result              string `xml:"Result"`
	ResultExplanation   string `xml:"ResultExplanation"`
	TransToken          string `xml:"TransToken"`
	TransactionAmount   string `xml:"TransactionAmount"`
	TransactionCurrency string `xml:"TransactionCurrency"`
}

// dpoCredentialResults are DPO's answers for a company token it doesn't
// know or a request it can't read as the company's.
var dpoCredentialResults = map[string]bool{"801": true, "802": true}

// call posts one XML request with the company token, the request's
// elements given in order as already-marshalled XML.
func (d *DPO) call(ctx context.Context, account uuid.UUID, request string, elements []byte, kinds ...string) (dpoAnswer, CardCredentials, error) {
	creds, err := d.cfg.credentials(ctx, account, append([]string{"company_token"}, kinds...)...)
	if err != nil {
		return dpoAnswer{}, nil, err
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><API3G><CompanyToken>`)
	_ = xml.EscapeText(&b, []byte(creds["company_token"]))
	b.WriteString(`</CompanyToken><Request>` + request + `</Request>`)
	b.Write(elements)
	b.WriteString(`</API3G>`)
	_, raw, err := d.cfg.send(ctx, http.MethodPost, "/API/v6/", "application/xml", []byte(b.String()), nil)
	if err != nil {
		return dpoAnswer{}, nil, err
	}
	var out dpoAnswer
	if err := xml.Unmarshal(raw, &out); err != nil || out.Result == "" {
		return dpoAnswer{}, nil, fmt.Errorf("%w: dpo's answer can't be read", ErrCardProvider)
	}
	if dpoCredentialResults[out.Result] {
		return out, nil, fmt.Errorf("%w: dpo: %s", ErrCardCredentials, out.ResultExplanation)
	}
	return out, creds, nil
}

// el is one XML element with escaped text.
func el(name, value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return "<" + name + ">" + b.String() + "</" + name + ">"
}

func (d *DPO) CreateHostedCheckout(ctx context.Context, r CardCheckoutRequest) (CardCheckout, error) {
	if r.SaveCard {
		return CardCheckout{}, ErrCardsUnsupported
	}
	if r.Reference == "" || r.AmountMinor <= 0 || r.ReturnURL == "" {
		return CardCheckout{}, errors.New("adapters: dpo needs a reference, an amount and a return URL")
	}
	amount, err := decimalAmount(r.AmountMinor, r.Currency)
	if err != nil {
		return CardCheckout{}, err
	}
	creds, err := d.cfg.credentials(ctx, uuid.Nil, "company_token", "service_type")
	if err != nil {
		return CardCheckout{}, err
	}
	desc := r.Description
	if desc == "" {
		desc = "VASPRO payment"
	}
	tx := "<Transaction>" + el("PaymentAmount", amount) + el("PaymentCurrency", r.Currency) + el("CompanyRef", r.Reference) +
		el("RedirectURL", r.ReturnURL) + el("BackURL", r.ReturnURL) + el("CompanyRefUnique", "1") + el("PTL", "1")
	if r.PayerEmail != "" {
		tx += el("customerEmail", r.PayerEmail)
	}
	tx += "</Transaction><Services><Service>" + el("ServiceType", creds["service_type"]) + el("ServiceDescription", desc) +
		el("ServiceDate", d.now().UTC().Format("2006/01/02 15:04")) + "</Service></Services>"
	ans, _, err := d.call(ctx, uuid.Nil, "createToken", []byte(tx), "service_type")
	if err != nil {
		return CardCheckout{}, fmt.Errorf("adapters: dpo createToken: %w", err)
	}
	if ans.Result != "000" || ans.TransToken == "" {
		return CardCheckout{}, fmt.Errorf("%w: dpo refused the payment (%s): %s", ErrCardProvider, ans.Result, ans.ResultExplanation)
	}
	return CardCheckout{RedirectURL: d.PageURL + "?ID=" + url.QueryEscape(ans.TransToken), ProviderReference: ans.TransToken}, nil
}

func (d *DPO) VerifyPayment(ctx context.Context, token string) (CardPayment, error) {
	ans, _, err := d.call(ctx, uuid.Nil, "verifyToken", []byte(el("TransactionToken", token)))
	if err != nil {
		return CardPayment{}, fmt.Errorf("adapters: dpo verifyToken: %w", err)
	}
	out := CardPayment{ProviderReference: token, Currency: ans.TransactionCurrency}
	switch ans.Result {
	case "000": // paid
		paid, err := minorAmount(ans.TransactionAmount, ans.TransactionCurrency)
		if err != nil {
			return CardPayment{}, fmt.Errorf("%w: dpo's amount: %w", ErrCardProvider, err)
		}
		out.Status, out.PaidMinor = CardSucceeded, paid
	case "900", "001", "003", "005", "007": // not paid yet, authorised, pending bank or queued
		out.Status = CardPending
	case "901": // declined
		out.Status, out.FailureCode = CardFailed, failureCode(ans.ResultExplanation)
	case "904":
		out.Status, out.FailureCode = CardCancelled, "cancelled_by_payer"
	case "903":
		out.Status, out.FailureCode = CardFailed, "expired"
	case "902":
		out.Status, out.FailureCode = CardFailed, "data_mismatch"
	default:
		return CardPayment{}, fmt.Errorf("%w: dpo answered %s: %s", ErrCardProvider, ans.Result, ans.ResultExplanation)
	}
	return out, nil
}

// dpoAck is the answer DPO expects to its notification.
var dpoAck = []byte(`<?xml version="1.0" encoding="utf-8"?><API3G><Response>OK</Response></API3G>`)

// ParseWebhook reads DPO's notification: the transaction token in the
// query (as its redirect carries it) or in an XML body (its push).
func (d *DPO) ParseWebhook(_ context.Context, n CardNotification) (CardWebhook, error) {
	token := n.Query.Get("TransactionToken")
	if token == "" {
		var push struct {
			XMLName          xml.Name `xml:"API3G"`
			TransactionToken string   `xml:"TransactionToken"`
		}
		if err := xml.Unmarshal(n.Body, &push); err != nil {
			return CardWebhook{}, ErrBadCardWebhook
		}
		token = push.TransactionToken
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 100 {
		return CardWebhook{}, ErrBadCardWebhook
	}
	return CardWebhook{ProviderReference: token, Ack: CardAck{ContentType: "application/xml", Body: dpoAck}}, nil
}

func (d *DPO) ChargeSaved(context.Context, string, CardChargeRequest) (CardPayment, error) {
	return CardPayment{}, ErrCardsUnsupported
}

func (d *DPO) Refund(ctx context.Context, token string, amountMinor int64) (CardRefund, error) {
	v, err := d.VerifyPayment(ctx, token)
	if err != nil {
		return CardRefund{}, err
	}
	if v.Status != CardSucceeded || amountMinor <= 0 || amountMinor > v.PaidMinor {
		return CardRefund{}, errors.New("adapters: dpo: a refund must be of a paid payment, more than 0 and at most what was paid")
	}
	amount, err := decimalAmount(amountMinor, v.Currency)
	if err != nil {
		return CardRefund{}, err
	}
	ans, _, err := d.call(ctx, uuid.Nil, "refundToken", []byte(el("TransactionToken", token)+el("refundAmount", amount)+el("refundDetails", "Refund")))
	if err != nil {
		return CardRefund{}, fmt.Errorf("adapters: dpo refundToken: %w", err)
	}
	if ans.Result != "000" {
		return CardRefund{}, fmt.Errorf("adapters: dpo refused the refund (%s): %s", ans.Result, ans.ResultExplanation)
	}
	return CardRefund{ProviderReference: token, AmountMinor: amountMinor}, nil
}

// CheckCredentials verifies a token that can't exist: DPO answers that
// the company token is unknown (802), or that the transaction is, which
// only a known company is told. DPO has no other harmless call.
func (d *DPO) CheckCredentials(ctx context.Context, account uuid.UUID) error {
	if _, _, err := d.call(ctx, account, "verifyToken", []byte(el("TransactionToken", "00000000-0000-0000-0000-000000000000"))); err != nil {
		return fmt.Errorf("adapters: dpo: %w", err)
	}
	return nil
}

// Package dpo fakes DPO Pay's (3G Direct Pay's) XML API v6 for tests
// (task 9.7b-2): a real HTTP server answering createToken, verifyToken
// and refundToken at /API/v6/ as DPO's documentation describes them,
// with result codes (000 paid, 900 not yet paid, 901 declined, 904
// cancelled, 802 company token unknown ...). Outcomes follow the
// amount's last whole digit, as tools/fakes/cardprovider's do. Built
// from the documentation, not a captured exchange: provisional until one.
package dpo

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
)

// Request is what DPO is sent, as the fake reads it.
type Request struct {
	XMLName          xml.Name `xml:"API3G"`
	CompanyToken     string   `xml:"CompanyToken"`
	Request          string   `xml:"Request"`
	TransactionToken string   `xml:"TransactionToken"`
	RefundAmount     string   `xml:"refundAmount"`
	RefundDetails    string   `xml:"refundDetails"`
	Transaction      struct {
		PaymentAmount    string `xml:"PaymentAmount"`
		PaymentCurrency  string `xml:"PaymentCurrency"`
		CompanyRef       string `xml:"CompanyRef"`
		RedirectURL      string `xml:"RedirectURL"`
		BackURL          string `xml:"BackURL"`
		CompanyRefUnique string `xml:"CompanyRefUnique"`
		PTL              string `xml:"PTL"`
		CustomerEmail    string `xml:"customerEmail"`
	} `xml:"Transaction"`
	Services []struct {
		ServiceType        string `xml:"ServiceType"`
		ServiceDescription string `xml:"ServiceDescription"`
		ServiceDate        string `xml:"ServiceDate"`
	} `xml:"Services>Service"`
}

type txn struct {
	token, ref, currency string
	amountMinor          int64
	finished             bool
	refunded             int64
}

// Fake is a DPO company with one company token and service type.
type Fake struct {
	server      *httptest.Server
	mu          sync.Mutex
	company     string
	serviceType string
	txns        map[string]*txn
	next        int
	down        bool
	Requests    []Request
}

// New is a DPO company whose token and service type are given.
func New(companyToken, serviceType string) *Fake {
	f := &Fake{company: companyToken, serviceType: serviceType, txns: map[string]*txn{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// URL is the API's base URL.
func (f *Fake) URL() string { return f.server.URL }

// Close stops the server.
func (f *Fake) Close() { f.server.Close() }

// Down makes every call answer 503.
func (f *Fake) Down(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// Pay is the payer finishing DPO's page for a token.
func (f *Fake) Pay(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.txns[token]; ok {
		t.finished = true
	}
}

// Webhook is DPO's notification about a transaction token, as its
// redirect and push carry it (the token in the query).
func (f *Fake) Webhook(token string) adapters.CardNotification {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := ""
	if t, ok := f.txns[token]; ok {
		ref = t.ref
	}
	return adapters.CardNotification{Header: http.Header{}, Query: url.Values{"TransactionToken": {token}, "CompanyRef": {ref}}}
}

func answer(w http.ResponseWriter, fields ...string) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><API3G>`)
	for i := 0; i+1 < len(fields); i += 2 {
		b.WriteString("<" + fields[i] + ">")
		_ = xml.EscapeText(&b, []byte(fields[i+1]))
		b.WriteString("</" + fields[i] + ">")
	}
	b.WriteString("</API3G>")
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(b.String()))
}

func parseAmount(s string) (int64, bool) {
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > 2 {
		return 0, false
	}
	w, err1 := strconv.ParseInt(whole, 10, 64)
	f, err2 := strconv.ParseInt((frac + "00")[:2], 10, 64)
	return w*100 + f, err1 == nil && err2 == nil && w >= 0
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/API/v6/" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var in Request
	if err := xml.NewDecoder(r.Body).Decode(&in); err != nil {
		answer(w, "Result", "804", "ResultExplanation", "Error in XML")
		return
	}
	f.Requests = append(f.Requests, in)
	if in.CompanyToken != f.company {
		answer(w, "Result", "802", "ResultExplanation", "Company token does not exist")
		return
	}
	switch in.Request {
	case "createToken":
		f.create(w, in)
	case "verifyToken":
		f.verify(w, in)
	case "refundToken":
		f.refund(w, in)
	default:
		answer(w, "Result", "803", "ResultExplanation", "No request or error in Request type name")
	}
}

func (f *Fake) create(w http.ResponseWriter, in Request) {
	amount, ok := parseAmount(in.Transaction.PaymentAmount)
	if !ok || amount <= 0 || in.Transaction.CompanyRef == "" || in.Transaction.PaymentCurrency == "" || in.Transaction.RedirectURL == "" ||
		len(in.Services) == 0 || in.Services[0].ServiceType != f.serviceType {
		answer(w, "Result", "950", "ResultExplanation", "Request missing mandatory fields")
		return
	}
	for _, t := range f.txns {
		if t.ref == in.Transaction.CompanyRef && in.Transaction.CompanyRefUnique == "1" {
			answer(w, "Result", "951", "ResultExplanation", "CompanyRef already exists")
			return
		}
	}
	f.next++
	token := fmt.Sprintf("TT%06d-0000-4000-8000-%012d", f.next, f.next)
	f.txns[token] = &txn{token: token, ref: in.Transaction.CompanyRef, currency: in.Transaction.PaymentCurrency, amountMinor: amount}
	answer(w, "Result", "000", "ResultExplanation", "Transaction created", "TransToken", token, "TransRef", fmt.Sprintf("R%08d", f.next))
}

func (f *Fake) verify(w http.ResponseWriter, in Request) {
	t, ok := f.txns[in.TransactionToken]
	if !ok {
		answer(w, "Result", "950", "ResultExplanation", "Transaction token does not exist")
		return
	}
	amount := fmt.Sprintf("%d.%02d", t.amountMinor/100, t.amountMinor%100)
	base := []string{"TransactionCurrency", t.currency, "TransactionAmount", amount, "CompanyRef", t.ref}
	if !t.finished {
		answer(w, append([]string{"Result", "900", "ResultExplanation", "Transaction not paid yet"}, base...)...)
		return
	}
	switch s, reason := cardprovider.Outcome(t.amountMinor); s {
	case adapters.CardSucceeded:
		answer(w, append([]string{"Result", "000", "ResultExplanation", "Transaction Paid", "CustomerCreditType", "Visa",
			"CustomerCredit", "4242", "TransactionApproval", "123456"}, base...)...)
	case adapters.CardPending:
		answer(w, append([]string{"Result", "003", "ResultExplanation", "Pending bank"}, base...)...)
	case adapters.CardCancelled:
		answer(w, append([]string{"Result", "904", "ResultExplanation", "Transaction cancelled"}, base...)...)
	default:
		explanation := "Transaction Declined: Insufficient funds"
		if reason != "insufficient_funds" {
			explanation = "Transaction Declined: 3DS authentication failed"
		}
		answer(w, append([]string{"Result", "901", "ResultExplanation", explanation}, base...)...)
	}
}

func (f *Fake) refund(w http.ResponseWriter, in Request) {
	t, ok := f.txns[in.TransactionToken]
	amount, okAmount := parseAmount(in.RefundAmount)
	paid := ok && t.finished
	if paid {
		s, _ := cardprovider.Outcome(t.amountMinor)
		paid = s == adapters.CardSucceeded
	}
	if !paid || !okAmount || amount <= 0 || t.refunded+amount > t.amountMinor {
		answer(w, "Result", "999", "ResultExplanation", "Refund refused")
		return
	}
	t.refunded += amount
	answer(w, "Result", "000", "ResultExplanation", "Refund successful")
}

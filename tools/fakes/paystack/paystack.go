// Package paystack fakes Paystack's API for tests (task 9.7b-2): a real
// HTTP server speaking Paystack's wire format as its documentation
// describes it (transaction initialize and verify, charge_authorization,
// refunds, balance, and charge.success webhooks signed with HMAC-SHA512
// of the body under the secret key). Outcomes follow the amount's last
// whole digit, as tools/fakes/cardprovider's do. Built from the
// documentation, not a captured exchange: provisional until one.
package paystack

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
)

// SignatureHeader is where Paystack signs its webhooks.
const SignatureHeader = "X-Paystack-Signature"

type txn struct {
	reference, email, currency string
	requested, charged         int64 // charged includes a fee passed to the customer
	finished                   bool
	save                       bool
	authCode                   string
	refunded                   int64
}

// Fake is a Paystack account with one secret key.
type Fake struct {
	server      *httptest.Server
	mu          sync.Mutex
	secret      string
	feeBPS      int64
	txns        map[string]*txn
	auths       map[string]string // authorization code → customer email
	next        int
	down        bool
	Initialized []map[string]any
	Charged     []map[string]any
}

// New is a Paystack account whose secret key is secret.
func New(secret string) *Fake {
	f := &Fake{secret: secret, txns: map[string]*txn{}, auths: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /transaction/initialize", f.initialize)
	mux.HandleFunc("GET /transaction/verify/{reference}", f.verify)
	mux.HandleFunc("POST /transaction/charge_authorization", f.chargeAuthorization)
	mux.HandleFunc("POST /refund", f.refund)
	mux.HandleFunc("GET /balance", f.balance)
	f.server = httptest.NewServer(f.auth(mux))
	return f
}

// URL is the API's base URL.
func (f *Fake) URL() string { return f.server.URL }

// Close stops the server.
func (f *Fake) Close() { f.server.Close() }

// PassFees turns on "pass fees to customers": the payer is charged the
// amount plus bps of it, and verify answers both amounts.
func (f *Fake) PassFees(bps int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.feeBPS = bps
}

// Down makes every call answer 503.
func (f *Fake) Down(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// Pay is the payer finishing the hosted page.
func (f *Fake) Pay(reference string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.txns[reference]; ok {
		t.finished = true
	}
}

// Webhook is Paystack's charge.success notification about reference,
// signed as Paystack signs.
func (f *Fake) Webhook(reference string) adapters.CardNotification {
	body, _ := json.Marshal(map[string]any{"event": "charge.success", "data": map[string]any{"reference": reference, "status": "success"}})
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(SignatureHeader, f.Sign(body))
	return adapters.CardNotification{Header: h, Body: body}
}

// Sign is Paystack's signature of body.
func (f *Fake) Sign(body []byte) string {
	m := hmac.New(sha512.New, []byte(f.secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (f *Fake) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+f.secret {
			reply(w, http.StatusUnauthorized, map[string]any{"status": false, "message": "Invalid key"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *Fake) fee(amount int64) int64 { return (amount*f.feeBPS + 9999) / 10000 }

func (f *Fake) initialize(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid JSON"})
		return
	}
	amount, ok := in["amount"].(float64)
	email, _ := in["email"].(string)
	ref, _ := in["reference"].(string)
	currency, _ := in["currency"].(string)
	if !ok || amount <= 0 || amount != float64(int64(amount)) || email == "" || ref == "" || currency == "" {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid amount, email, reference or currency"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.txns[ref]; dup {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Duplicate Transaction Reference"})
		return
	}
	save := false
	if meta, ok := in["metadata"].(map[string]any); ok {
		save, _ = meta["save_card"].(bool)
	}
	t := &txn{reference: ref, email: email, currency: currency, requested: int64(amount), save: save}
	t.charged = t.requested + f.fee(t.requested)
	f.txns[ref] = t
	f.Initialized = append(f.Initialized, in)
	f.next++
	access := fmt.Sprintf("acc_%06d", f.next)
	reply(w, http.StatusOK, map[string]any{"status": true, "message": "Authorization URL created",
		"data": map[string]any{"authorization_url": "https://checkout.paystack.com/" + access, "access_code": access, "reference": ref}})
}

// data is a transaction as verify and charge_authorization answer it.
func (f *Fake) data(t *txn) map[string]any {
	status, reason := "abandoned", ""
	amount := t.requested
	if t.finished {
		var s adapters.CardStatus
		s, reason = cardprovider.Outcome(t.requested)
		switch s {
		case adapters.CardSucceeded:
			status, reason, amount = "success", "Approved", t.charged
		case adapters.CardPending:
			status = "ongoing"
		case adapters.CardCancelled:
			status, reason = "abandoned", "Transaction cancelled by customer"
		default:
			status = "failed"
			if reason == "insufficient_funds" {
				reason = "Insufficient Funds"
			} else {
				reason = "3DS Authentication Failed"
			}
		}
	}
	out := map[string]any{"reference": t.reference, "status": status, "gateway_response": reason, "amount": amount,
		"requested_amount": t.requested, "currency": t.currency, "channel": "card",
		"customer": map[string]any{"email": t.email}, "metadata": map[string]any{"save_card": t.save}}
	if status == "success" {
		if t.authCode == "" {
			f.next++
			t.authCode = fmt.Sprintf("AUTH_%06d", f.next)
			f.auths[t.authCode] = t.email
		}
		out["authorization"] = map[string]any{"authorization_code": t.authCode, "card_type": "visa ", "last4": "4081",
			"exp_month": "12", "exp_year": "2030", "channel": "card", "reusable": true}
	}
	return out
}

func (f *Fake) verify(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.txns[r.PathValue("reference")]
	if !ok {
		reply(w, http.StatusNotFound, map[string]any{"status": false, "message": "Transaction reference not found"})
		return
	}
	reply(w, http.StatusOK, map[string]any{"status": true, "message": "Verification successful", "data": f.data(t)})
}

func (f *Fake) chargeAuthorization(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid JSON"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Charged = append(f.Charged, in)
	code, _ := in["authorization_code"].(string)
	email, _ := in["email"].(string)
	ref, _ := in["reference"].(string)
	amount, ok := in["amount"].(float64)
	owner, known := f.auths[code]
	if !known || owner != email {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid authorization code or email"})
		return
	}
	if !ok || amount <= 0 || ref == "" {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid amount or reference"})
		return
	}
	if _, dup := f.txns[ref]; dup {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Duplicate Transaction Reference"})
		return
	}
	currency, _ := in["currency"].(string)
	t := &txn{reference: ref, email: email, currency: currency, requested: int64(amount), finished: true, authCode: code}
	t.charged = t.requested + f.fee(t.requested)
	f.txns[ref] = t
	reply(w, http.StatusOK, map[string]any{"status": true, "message": "Charge attempted", "data": f.data(t)})
}

func (f *Fake) refund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Transaction string `json:"transaction"`
		Amount      int64  `json:"amount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Invalid JSON"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.txns[in.Transaction]
	if !ok || f.data(t)["status"] != "success" {
		reply(w, http.StatusNotFound, map[string]any{"status": false, "message": "Transaction not found"})
		return
	}
	if in.Amount <= 0 || t.refunded+in.Amount > t.requested {
		reply(w, http.StatusBadRequest, map[string]any{"status": false, "message": "Refund amount cannot be more than the transaction amount"})
		return
	}
	t.refunded += in.Amount
	reply(w, http.StatusOK, map[string]any{"status": true, "message": "Refund has been queued for processing",
		"data": map[string]any{"transaction": map[string]any{"reference": t.reference}, "amount": in.Amount, "status": "pending"}})
}

func (f *Fake) balance(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]any{"status": true, "message": "Balances retrieved",
		"data": []map[string]any{{"currency": "KES", "balance": 0}}})
}

// Reference is the newest transaction's reference whose email is email
// (tests that start through payments, which picks the reference).
func (f *Fake) Reference(email string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.Initialized) - 1; i >= 0; i-- {
		if strings.EqualFold(fmt.Sprint(f.Initialized[i]["email"]), email) {
			return fmt.Sprint(f.Initialized[i]["reference"])
		}
	}
	return ""
}

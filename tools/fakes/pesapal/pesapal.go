// Package pesapal fakes Pesapal's API 3.0 for tests (task 9.7b-2): a
// real HTTP server speaking its wire format as its documentation
// describes it (Auth/RequestToken, URLSetup/RegisterIPN,
// Transactions/SubmitOrderRequest, GetTransactionStatus, RefundRequest),
// amounts as decimal numbers, and IPN notifications (unsigned) by GET
// or POST. Outcomes follow the amount's last whole digit, as
// tools/fakes/cardprovider's do. Built from the documentation, not a
// captured exchange: provisional until one.
package pesapal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
)

type order struct {
	tracking, reference, currency, email, confirmation string
	amountMinor                                        int64
	finished                                           bool
	refunded                                           int64
}

// Fake is a Pesapal merchant with one consumer key and secret.
type Fake struct {
	server      *httptest.Server
	mu          sync.Mutex
	key, secret string
	tokens      map[string]bool
	ipns        map[string]string // ipn_id → url
	orders      map[string]*order
	next        int
	down        bool
	TokenIssues int
	Submitted   []map[string]any
	Registered  []map[string]any
	Refunds     []map[string]any
}

// New is a Pesapal merchant whose consumer key and secret are given.
func New(key, secret string) *Fake {
	f := &Fake{key: key, secret: secret, tokens: map[string]bool{}, ipns: map[string]string{}, orders: map[string]*order{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/Auth/RequestToken", f.requestToken)
	mux.HandleFunc("POST /api/URLSetup/RegisterIPN", f.bearer(f.registerIPN))
	mux.HandleFunc("POST /api/Transactions/SubmitOrderRequest", f.bearer(f.submit))
	mux.HandleFunc("GET /api/Transactions/GetTransactionStatus", f.bearer(f.status))
	mux.HandleFunc("POST /api/Transactions/RefundRequest", f.bearer(f.refund))
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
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

// ExpireTokens makes every token issued so far refused.
func (f *Fake) ExpireTokens() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = map[string]bool{}
}

// Pay is the payer finishing the hosted page for an order.
func (f *Fake) Pay(tracking string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.orders[tracking]; ok {
		o.finished = true
	}
}

// Webhook is Pesapal's IPN about an order, by GET as registered.
func (f *Fake) Webhook(tracking string) adapters.CardNotification {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := ""
	if o, ok := f.orders[tracking]; ok {
		ref = o.reference
	}
	q := url.Values{"OrderTrackingId": {tracking}, "OrderNotificationType": {"IPNCHANGE"}, "OrderMerchantReference": {ref}}
	return adapters.CardNotification{Header: http.Header{}, Query: q}
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func apiError(code, message string) map[string]any {
	return map[string]any{"error": map[string]any{"error_type": "api_error", "code": code, "message": message}, "status": "500"}
}

func (f *Fake) requestToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key    string `json:"consumer_key"`
		Secret string `json:"consumer_secret"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.Key != f.key || in.Secret != f.secret {
		reply(w, http.StatusUnauthorized, apiError("invalid_consumer_key_or_secret_provided", "Invalid consumer_key or consumer_secret provided"))
		return
	}
	f.TokenIssues++
	token := fmt.Sprintf("tok_%06d", f.TokenIssues)
	f.tokens[token] = true
	reply(w, http.StatusOK, map[string]any{"token": token, "expiryDate": "2099-01-01T00:05:00Z", "error": nil, "status": "200",
		"message": "Request processed successfully"})
}

func (f *Fake) bearer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok {
			reply(w, http.StatusUnauthorized, apiError("invalid_api_token", "Invalid access token"))
			return
		}
		next(w, r)
	}
}

func (f *Fake) registerIPN(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	u, _ := in["url"].(string)
	kind, _ := in["ipn_notification_type"].(string)
	if !strings.HasPrefix(u, "https://") || (kind != "GET" && kind != "POST") {
		reply(w, http.StatusOK, apiError("invalid_ipn_url", "Invalid IPN URL or notification type"))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Registered = append(f.Registered, in)
	f.next++
	id := fmt.Sprintf("ipn-%06d", f.next)
	f.ipns[id] = u
	reply(w, http.StatusOK, map[string]any{"url": u, "ipn_id": id, "notification_type": 0, "ipn_status": 1, "error": nil, "status": "200"})
}

var amountRe = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,2})?$`)

func (f *Fake) submit(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		reply(w, http.StatusOK, apiError("invalid_json", "Invalid request"))
		return
	}
	id, _ := in["id"].(string)
	currency, _ := in["currency"].(string)
	desc, _ := in["description"].(string)
	notification, _ := in["notification_id"].(string)
	amount, isNumber := in["amount"].(json.Number)
	billing, _ := in["billing_address"].(map[string]any)
	email, _ := billing["email_address"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Submitted = append(f.Submitted, in)
	switch {
	case id == "" || len(id) > 50:
		reply(w, http.StatusOK, apiError("invalid_merchant_reference", "Invalid merchant reference"))
		return
	case !isNumber || !amountRe.MatchString(amount.String()):
		reply(w, http.StatusOK, apiError("invalid_amount", "Invalid amount"))
		return
	case len(desc) > 100:
		reply(w, http.StatusOK, apiError("invalid_description", "Description too long"))
		return
	case f.ipns[notification] == "":
		reply(w, http.StatusOK, apiError("invalid_notification_id", "Invalid notification_id"))
		return
	case email == "":
		reply(w, http.StatusOK, apiError("invalid_billing_address", "An email address or phone number is required"))
		return
	}
	whole, frac, _ := strings.Cut(amount.String(), ".")
	w64, _ := strconv.ParseInt(whole, 10, 64)
	f64, _ := strconv.ParseInt((frac + "00")[:2], 10, 64)
	f.next++
	tracking := fmt.Sprintf("trk-%06d-%s", f.next, id[:min(8, len(id))])
	f.orders[tracking] = &order{tracking: tracking, reference: id, currency: currency, email: email, amountMinor: w64*100 + f64}
	reply(w, http.StatusOK, map[string]any{"order_tracking_id": tracking, "merchant_reference": id,
		"redirect_url": "https://pay.pesapal.com/iframe/PesapalIframe3/Index?OrderTrackingId=" + tracking, "error": nil, "status": "200"})
}

func (f *Fake) status(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[r.URL.Query().Get("orderTrackingId")]
	if !ok {
		reply(w, http.StatusOK, apiError("invalid_order_tracking_id", "Invalid order tracking id"))
		return
	}
	code, desc, message, confirmation := 0, "INVALID", "Request processed successfully", ""
	if o.finished {
		s, reason := cardprovider.Outcome(o.amountMinor)
		switch s {
		case adapters.CardSucceeded:
			if o.confirmation == "" {
				f.next++
				o.confirmation = fmt.Sprintf("CONF%06d", f.next)
			}
			code, desc, confirmation = 1, "COMPLETED", o.confirmation
		case adapters.CardPending:
			code, desc = 0, "PENDING"
		case adapters.CardCancelled:
			code, desc, message = 2, "FAILED", "Transaction cancelled by customer"
		default:
			code, desc, message = 2, "FAILED", "Insufficient funds"
			if reason != "insufficient_funds" {
				message = "3DS authentication failed"
			}
		}
	}
	amount := json.Number(fmt.Sprintf("%d.%02d", o.amountMinor/100, o.amountMinor%100))
	reply(w, http.StatusOK, map[string]any{"payment_method": "Visa", "amount": amount, "created_date": "2026-12-07T10:00:00",
		"confirmation_code": confirmation, "payment_status_description": desc, "description": message, "message": message,
		"payment_account": "444444xxxxxx4444", "status_code": code, "merchant_reference": o.reference, "currency": o.currency,
		"error": map[string]any{"error_type": nil, "code": nil, "message": nil}, "status": "200"})
}

func (f *Fake) refund(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Refunds = append(f.Refunds, in)
	conf, _ := in["confirmation_code"].(string)
	amt, _ := in["amount"].(string)
	var o *order
	for _, x := range f.orders {
		if conf != "" && x.confirmation == conf {
			o = x
		}
	}
	whole, frac, _ := strings.Cut(amt, ".")
	w64, err1 := strconv.ParseInt(whole, 10, 64)
	f64, err2 := strconv.ParseInt((frac + "00")[:2], 10, 64)
	minor := w64*100 + f64
	if o == nil || err1 != nil || err2 != nil || minor <= 0 || o.refunded+minor > o.amountMinor {
		reply(w, http.StatusOK, map[string]any{"status": "500", "message": "Refund request failed"})
		return
	}
	o.refunded += minor
	reply(w, http.StatusOK, map[string]any{"status": "200", "message": "Refund request successfully"})
}

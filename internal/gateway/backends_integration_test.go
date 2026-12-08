//go:build integration

package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
)

// fakeSessions resolves the tokens it holds and rejects the rest, like
// identity's ResolveSession.
type fakeSessions map[string][2]string // token → {session id, user id}

func (f fakeSessions) ResolveSession(_ context.Context, token string) (string, string, error) {
	v, ok := f[token]
	if !ok {
		return "", "", errInvalidSession
	}
	return v[0], v[1], nil
}

// recordingBackend stands in for a backend service and records what
// the gateway forwarded to it.
type recordingBackend struct {
	*httptest.Server
	mu    sync.Mutex
	calls []*http.Request
}

func newRecordingBackend(t *testing.T) *recordingBackend {
	t.Helper()
	b := &recordingBackend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.calls = append(b.calls, r.Clone(context.Background()))
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *recordingBackend) last(t *testing.T) *http.Request {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.calls) == 0 {
		t.Fatal("the backend was never called")
	}
	return b.calls[len(b.calls)-1]
}

func (b *recordingBackend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

// newBackendsGateway routes to fake backends. others are the ledger's,
// payments', webhooks', contacts' and messaging's, in that order, all optional: a
// fresh recording backend stands in for each one not given.
func newBackendsGateway(t *testing.T, identity, accounts *recordingBackend, sessions SessionResolver, others ...*recordingBackend) http.Handler {
	t.Helper()
	return newBackendsGatewayWithLog(t, slog.Default(), identity, accounts, sessions, others...)
}

// newBackendsGatewayWithLog is newBackendsGateway logging to logger.
func newBackendsGatewayWithLog(t *testing.T, logger *slog.Logger, identity, accounts *recordingBackend, sessions SessionResolver, others ...*recordingBackend) http.Handler {
	t.Helper()
	root := repoRoot(t)
	for len(others) < 5 {
		others = append(others, newRecordingBackend(t))
	}
	ledger, payments, webhooks, contacts, messaging := others[:1], others[1], others[2], others[3], others[4]
	cfg := Config{
		IdentityBaseURL:      identity.URL,
		IdentityOpenAPIPath:  filepath.Join(root, "docs/api/identity.yaml"),
		AccountsBaseURL:      accounts.URL,
		AccountsOpenAPIPath:  filepath.Join(root, "docs/api/accounts.yaml"),
		LedgerBaseURL:        ledger[0].URL,
		LedgerOpenAPIPath:    filepath.Join(root, "docs/api/ledger.yaml"),
		PaymentsBaseURL:      payments.URL,
		PaymentsOpenAPIPath:  filepath.Join(root, "docs/api/payments.yaml"),
		WebhooksBaseURL:      webhooks.URL,
		WebhooksOpenAPIPath:  filepath.Join(root, "docs/api/webhooks.yaml"),
		ContactsBaseURL:      contacts.URL,
		ContactsOpenAPIPath:  filepath.Join(root, "docs/api/contacts.yaml"),
		MessagingBaseURL:     messaging.URL,
		MessagingOpenAPIPath: filepath.Join(root, "docs/api/messaging.yaml"),
	}
	if backendsConfig != nil {
		backendsConfig(&cfg)
	}
	svc, err := New(cfg, testkit.StartRedis(t), clock.Real{}, logger, nil, sessions)
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	return svc.Router()
}

// backendsConfig, when set, changes the next harness gateway's Config.
var backendsConfig func(*Config)

func send(t *testing.T, h http.Handler, method, path string, headers map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec.Code, decoded
}

// TestGatewayBackends_Ledger: /v1/ledger/ (task 3.4b) is routed like
// /v1/accounts/: a session is required, the user and session are
// forwarded and spoofed copies replaced, and requests are validated
// against the ledger's own spec before the ledger sees them.
func TestGatewayBackends_Ledger(t *testing.T) {
	identity, accounts, ledger := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, ledger)
	price := map[string]string{"service_code": "sms", "currency": "KES", "minor_per_token": "80", "effective_from": "2026-01-01T00:00:00Z"}

	t.Run("a staff price call reaches the ledger with the session's user, not the token or a spoofed user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodPost, "/v1/ledger/staff/token-prices",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kl1", headerUserID: "33333333-3333-3333-3333-333333333333"}, price)
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := ledger.last(t)
		if req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" ||
			req.Header.Get(headerSessionID) != "11111111-1111-1111-1111-111111111111" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded user %q session %q auth %q", req.Header.Get(headerUserID), req.Header.Get(headerSessionID), req.Header.Get("Authorization"))
		}
	})
	t.Run("no session is 401 and never reaches the ledger", func(t *testing.T) {
		before := ledger.count()
		status, body := send(t, gw, http.MethodGet, "/v1/ledger/staff/token-prices", nil, nil)
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || ledger.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("validated against the ledger's spec", func(t *testing.T) {
		before := ledger.count()
		bad := map[string]string{"service_code": "sms", "currency": "KES"}
		status, body := send(t, gw, http.MethodPost, "/v1/ledger/staff/token-prices",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kl2"}, bad)
		if status != http.StatusBadRequest || body["code"] != "VAL-4000" || ledger.count() != before {
			t.Fatalf("got %d %v, want 400 VAL-4000 before the ledger", status, body)
		}
	})
	t.Run("a write without an Idempotency-Key is refused at the edge", func(t *testing.T) {
		before := ledger.count()
		status, _ := send(t, gw, http.MethodPost, "/v1/ledger/staff/token-prices/"+uuid.NewString()+"/approval",
			map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status != http.StatusBadRequest || ledger.count() != before {
			t.Fatalf("got %d", status)
		}
	})
	t.Run("a dashboard wallet route reaches the ledger with the session's user (task 3.9)", func(t *testing.T) {
		tenant := uuid.NewString()
		status, _ := send(t, gw, http.MethodGet, "/v1/ledger/tenants/"+tenant+"/token-quote?service_code=sms&currency=KES&tokens=100",
			map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := ledger.last(t)
		if req.URL.Path != "/v1/ledger/tenants/"+tenant+"/token-quote" || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" {
			t.Fatalf("forwarded %s as %q", req.URL.Path, req.Header.Get(headerUserID))
		}
		before := ledger.count()
		status, body := send(t, gw, http.MethodGet, "/v1/ledger/tenants/"+tenant+"/token-quote?service_code=sms",
			map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status != http.StatusBadRequest || body["code"] != "VAL-4000" || ledger.count() != before {
			t.Fatalf("a quote without tokens: %d %v, want 400 before the ledger", status, body)
		}
	})
	t.Run("ledger paths never fall through to identity", func(t *testing.T) {
		before := identity.count()
		_, _ = send(t, gw, http.MethodGet, "/v1/ledger/unknown", map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if identity.count() != before {
			t.Fatal("a /v1/ledger/ request reached identity")
		}
	})
}

func TestGatewayBackends(t *testing.T) {
	identity := newRecordingBackend(t)
	accounts := newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions)
	createTenant := map[string]string{"display_name": "Acme", "country_code": "KE"}

	t.Run("an accounts call with a valid session reaches accounts with the user, not the token", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodPost, "/v1/accounts/tenants",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "k1"}, createTenant)
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := accounts.last(t)
		if req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" ||
			req.Header.Get(headerSessionID) != "11111111-1111-1111-1111-111111111111" {
			t.Fatalf("forwarded user %q session %q", req.Header.Get(headerUserID), req.Header.Get(headerSessionID))
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("the session token was forwarded to accounts")
		}
	})
	t.Run("a client cannot spoof the forwarded user", func(t *testing.T) {
		_, _ = send(t, gw, http.MethodGet, "/v1/accounts/tenants/abc",
			map[string]string{"Authorization": "Bearer sess_good", headerUserID: "33333333-3333-3333-3333-333333333333"}, nil)
		if got := accounts.last(t).Header.Get(headerUserID); got != "22222222-2222-2222-2222-222222222222" {
			t.Fatalf("accounts saw user %q, want the session's", got)
		}
	})
	t.Run("identity never receives client-sent user headers", func(t *testing.T) {
		_, _ = send(t, gw, http.MethodGet, "/v1/auth/sessions",
			map[string]string{"Authorization": "Bearer sess_good", headerUserID: "33333333-3333-3333-3333-333333333333", headerSessionID: "x"}, nil)
		req := identity.last(t)
		if req.Header.Get(headerUserID) != "" || req.Header.Get(headerSessionID) != "" {
			t.Fatal("identity received client-sent user headers")
		}
		if req.Header.Get("Authorization") != "Bearer sess_good" {
			t.Fatal("identity's own routes must still get the bearer token")
		}
	})
	for name, auth := range map[string]string{
		"no session token":    "",
		"an unknown token":    "Bearer sess_bad",
		"a non-bearer header": "Basic abc",
	} {
		t.Run("accounts with "+name+" is 401 AUTH-4010 and never reaches accounts", func(t *testing.T) {
			before := accounts.count()
			headers := map[string]string{"Idempotency-Key": "k-" + name}
			if auth != "" {
				headers["Authorization"] = auth
			}
			status, body := send(t, gw, http.MethodPost, "/v1/accounts/tenants", headers, createTenant)
			if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" {
				t.Fatalf("got %d %v, want 401 AUTH-4010", status, body)
			}
			if accounts.count() != before {
				t.Fatal("accounts was called")
			}
		})
	}
	t.Run("an accounts request is validated against accounts' own spec", func(t *testing.T) {
		before := accounts.count()
		status, body := send(t, gw, http.MethodPost, "/v1/accounts/tenants",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "k-bad"}, map[string]string{"country_code": "KE"})
		if status != http.StatusBadRequest || body["code"] != "VAL-4000" {
			t.Fatalf("got %d %v, want 400 VAL-4000", status, body)
		}
		if accounts.count() != before {
			t.Fatal("an invalid request reached accounts")
		}
	})
	t.Run("a KYC vendor's webhook reaches accounts with no session and no Idempotency-Key", func(t *testing.T) {
		before := accounts.count()
		status, body := send(t, gw, http.MethodPost, "/v1/accounts/kyc/webhooks/fake",
			map[string]string{headerUserID: "33333333-3333-3333-3333-333333333333"}, map[string]string{"provider_ref": "fkyc_1", "status": "passed"})
		if status != http.StatusOK || accounts.count() != before+1 {
			t.Fatalf("got %d %v, accounts calls %d → %d", status, body, before, accounts.count())
		}
		if got := accounts.last(t).Header.Get(headerUserID); got != "" {
			t.Fatalf("a client-sent user header reached accounts on the public route: %q", got)
		}
	})
	t.Run("only operations the spec marks public skip the session", func(t *testing.T) {
		before := accounts.count()
		status, body := send(t, gw, http.MethodPost, "/v1/accounts/tenants/"+uuid.NewString()+"/kyc-checks",
			map[string]string{"Idempotency-Key": "k-kyc"}, map[string]string{"kind": "individual"})
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || accounts.count() != before {
			t.Fatalf("starting KYC without a session: got %d %v", status, body)
		}
	})
	t.Run("a 5 MB document upload passes the gateway; 1 MB still bounds everything else", func(t *testing.T) {
		uploadPath := "/v1/accounts/tenants/" + uuid.NewString() + "/documents"
		big := append([]byte("%PDF-1.4\n"), make([]byte, 5<<20)...)
		before := accounts.count()
		if status, body := sendMultipart(t, gw, uploadPath, "sess_good", "incorporation_cert", big); status != http.StatusOK || accounts.count() != before+1 {
			t.Fatalf("5 MB upload: got %d %v", status, body)
		}
		huge := append([]byte("%PDF-1.4\n"), make([]byte, 12<<20)...)
		if status, body := sendMultipart(t, gw, uploadPath, "sess_good", "incorporation_cert", huge); status != http.StatusRequestEntityTooLarge || body["code"] != "VAL-4008" || accounts.count() != before+1 {
			t.Fatalf("12 MB upload: got %d %v, want 413 VAL-4008 before accounts", status, body)
		}
		status, _ := send(t, gw, http.MethodPost, "/v1/accounts/tenants",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "k-big"},
			map[string]string{"display_name": strings.Repeat("x", 2<<20), "country_code": "KE"})
		if status < 400 || accounts.count() != before+1 {
			t.Fatalf("a 2 MB JSON body: got %d, accounts calls %d; want it refused at the gateway", status, accounts.count()-before)
		}
	})
	t.Run("identity routes still go to identity", func(t *testing.T) {
		before := identity.count()
		status, _ := send(t, gw, http.MethodPost, "/v1/auth/signups",
			map[string]string{"Idempotency-Key": "k-signup"}, map[string]string{"email": "ada@example.com", "full_name": "Ada"})
		if status != http.StatusOK || identity.count() != before+1 {
			t.Fatalf("got %d, identity calls %d → %d", status, before, identity.count())
		}
	})
}

// sendMultipart posts a document upload as the dashboard would.
func sendMultipart(t *testing.T, h http.Handler, path, token, docType string, data []byte) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("type", docType)
	part, _ := form.CreateFormFile("file", "document.pdf")
	_, _ = part.Write(data)
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "k-"+docType+strconv.Itoa(len(data)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec.Code, decoded
}

// TestGatewayBackends_Payments: /v1/payments/ (task 4.3) is routed like
// the ledger: a session is required, the user is forwarded and a
// spoofed copy replaced, the token isn't forwarded, and payments paths
// never fall through to identity.
func TestGatewayBackends_Payments(t *testing.T) {
	identity, accounts, ledger, payments := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, ledger, payments)
	path := "/v1/payments/tenants/" + uuid.NewString() + "/topup-details"

	t.Run("top-up details reach payments with the session's user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, path,
			map[string]string{"Authorization": "Bearer sess_good", headerUserID: "33333333-3333-3333-3333-333333333333"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := payments.last(t)
		if req.URL.Path != path || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %s as %q with auth %q", req.URL.Path, req.Header.Get(headerUserID), req.Header.Get("Authorization"))
		}
	})
	t.Run("no session is 401 and never reaches payments", func(t *testing.T) {
		before := payments.count()
		status, body := send(t, gw, http.MethodGet, path, nil, nil)
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || payments.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("payments paths never fall through to identity", func(t *testing.T) {
		before := identity.count()
		status, _ := send(t, gw, http.MethodGet, "/v1/payments/not-an-operation", map[string]string{"Authorization": "Bearer sess_good"}, nil)
		if status == http.StatusOK || identity.count() != before {
			t.Fatalf("got %d, identity called %d times", status, identity.count()-before)
		}
	})
}

// TestGatewayBackends_PaymentsCallbacks (task 4.4): a rail callback
// reaches payments with no session and no Idempotency-Key, and every
// forwarded request carries the address the gateway saw in
// X-Vaspro-Client-Ip, never one the caller sent.
func TestGatewayBackends_PaymentsCallbacks(t *testing.T) {
	identity, accounts, ledger, payments := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, ledger, payments)
	const clientIPHeader = "X-Vaspro-Client-Ip"

	callback := "/v1/payments/callbacks/daraja/" + uuid.NewString() + "/" + strings.Repeat("ab", 32) + "/stk"
	status, body := send(t, gw, http.MethodPost, callback, map[string]string{clientIPHeader: "196.201.214.200"},
		map[string]any{"Body": map[string]any{"stkCallback": map[string]any{"ResultCode": 0}}})
	if status != http.StatusOK {
		t.Fatalf("callback: %d %v", status, body)
	}
	req := payments.last(t)
	if req.URL.Path != callback || req.Header.Get(clientIPHeader) != "192.0.2.1" {
		t.Fatalf("forwarded %s with client IP %q, want the connection's 192.0.2.1", req.URL.Path, req.Header.Get(clientIPHeader))
	}

	confirmation := "/v1/payments/callbacks/daraja/" + uuid.NewString() + "/" + strings.Repeat("ab", 32) + "/c2b/confirmation"
	if status, body := send(t, gw, http.MethodPost, confirmation, nil, map[string]any{"TransID": "RKTQDM7W6S"}); status != http.StatusOK || payments.last(t).URL.Path != confirmation {
		t.Fatalf("a C2B confirmation (task 4.5): %d %v", status, body)
	}

	status, _ = send(t, gw, http.MethodGet, "/v1/payments/tenants/"+uuid.NewString()+"/topup-details",
		map[string]string{"Authorization": "Bearer sess_good", clientIPHeader: "10.0.0.1"}, nil)
	if status != http.StatusOK || payments.last(t).Header.Get(clientIPHeader) != "192.0.2.1" {
		t.Fatalf("a dashboard call: %d, client IP %q", status, payments.last(t).Header.Get(clientIPHeader))
	}
}

// TestGatewayBackends_StatementImportLimit (task 4.6): a statement
// import may carry up to 10 MB, like a document upload; other payments
// writes keep the 1 MB limit.
func TestGatewayBackends_StatementImportLimit(t *testing.T) {
	identity, accounts, ledger, payments := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, ledger, payments)
	headers := map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "si1"}
	body := func(size int) map[string]any {
		return map[string]any{"rail_account_id": uuid.NewString(), "date": "2026-11-11", "csv": strings.Repeat("x", size)}
	}
	if status, got := send(t, gw, http.MethodPost, "/v1/payments/staff/statement-imports", headers, body(5<<20)); status != http.StatusOK {
		t.Fatalf("a 5 MB statement: %d %v", status, got)
	}
	before := payments.count()
	headers["Idempotency-Key"] = "si2"
	if status, got := send(t, gw, http.MethodPost, "/v1/payments/staff/statement-imports", headers, body(12<<20)); status != http.StatusRequestEntityTooLarge || got["code"] != "VAL-4008" || payments.count() != before {
		t.Fatalf("a 12 MB statement: %d %v", status, got)
	}
	headers["Idempotency-Key"] = "si3"
	big := map[string]any{"account_number": strings.Repeat("x", 2<<20), "reason": "x"}
	if status, _ := send(t, gw, http.MethodPost, "/v1/payments/staff/collection-notices/"+uuid.NewString()+"/match", headers, big); status == http.StatusOK || payments.count() != before {
		t.Fatalf("2 MB elsewhere: %d", status)
	}
}

// TestGatewayBackends_Checkout (task 4.8): the hosted page and the
// public checkout API reach payments with no session, the page without
// spec validation; a client-sent user header is still stripped.
func TestGatewayBackends_Checkout(t *testing.T) {
	identity, accounts, ledger, payments := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	gw := newBackendsGateway(t, identity, accounts, fakeSessions{}, ledger, payments)
	token := "eyJsIjoiMSJ9.c2lnbmF0dXJl" // gitleaks:allow -- a made-up token: base64 of {"l":"1"} and "signature"; the recording backend never checks it
	spoof := map[string]string{headerUserID: "33333333-3333-3333-3333-333333333333"}

	if status, _ := send(t, gw, http.MethodGet, "/pay/"+token, spoof, nil); status != http.StatusOK {
		t.Fatalf("the page: %d", status)
	}
	if req := payments.last(t); req.URL.Path != "/pay/"+token || req.Header.Get(headerUserID) != "" {
		t.Fatalf("forwarded %s with user %q", req.URL.Path, req.Header.Get(headerUserID))
	}
	if status, _ := send(t, gw, http.MethodGet, "/pay/static/checkout.js", nil, nil); status != http.StatusOK || payments.last(t).URL.Path != "/pay/static/checkout.js" {
		t.Fatalf("the script: %d", status)
	}
	if status, body := send(t, gw, http.MethodGet, "/v1/payments/checkout/"+token, nil, nil); status != http.StatusOK {
		t.Fatalf("the public API: %d %v", status, body)
	}
	if status, body := send(t, gw, http.MethodPost, "/v1/payments/checkout/"+token+"/payments", map[string]string{"Idempotency-Key": "c1"},
		map[string]any{"payer_phone": "+254708374149"}); status != http.StatusOK {
		t.Fatalf("a payment: %d %v", status, body)
	}
	// Pay now on VASPRO's invoices (task 9.7-2): its page and public API,
	// no session, a spoofed user stripped.
	payNow := "AbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbAbc"
	if status, _ := send(t, gw, http.MethodGet, "/pay/i/"+payNow, spoof, nil); status != http.StatusOK {
		t.Fatalf("the Pay now page: %d", status)
	}
	if req := payments.last(t); req.URL.Path != "/pay/i/"+payNow || req.Header.Get(headerUserID) != "" {
		t.Fatalf("forwarded %s with user %q", req.URL.Path, req.Header.Get(headerUserID))
	}
	if status, body := send(t, gw, http.MethodGet, "/v1/payments/invoice-checkout/"+payNow, nil, nil); status != http.StatusOK {
		t.Fatalf("Pay now's public API: %d %v", status, body)
	}
	if status, body := send(t, gw, http.MethodPost, "/v1/payments/invoice-checkout/"+payNow+"/payments", map[string]string{"Idempotency-Key": "c2"},
		map[string]any{"payer_phone": "+254708374149"}); status != http.StatusOK {
		t.Fatalf("a Pay now payment: %d %v", status, body)
	}
	before := payments.count()
	if status, _ := send(t, gw, http.MethodGet, "/v1/payments/tenants/"+uuid.NewString()+"/topup-details", nil, nil); status != http.StatusUnauthorized || payments.count() != before {
		t.Fatalf("a dashboard route still needs a session: %d", status)
	}
}

// TestGatewayBackends_Webhooks: /v1/webhooks/ (task 5.5) is routed like
// payments: a session is required, the user and session are forwarded
// and spoofed copies replaced, the token isn't forwarded, requests are
// validated against webhooks' own spec, and nothing falls through to
// identity.
func TestGatewayBackends_Webhooks(t *testing.T) {
	identity, accounts, webhooks := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, newRecordingBackend(t), newRecordingBackend(t), webhooks)
	base := "/v1/webhooks/tenants/" + uuid.NewString()
	auth := map[string]string{"Authorization": "Bearer sess_good"}

	t.Run("an endpoint is created with the session's user, not the token or a spoofed user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodPost, base+"/endpoints",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kw1", headerUserID: "33333333-3333-3333-3333-333333333333"},
			map[string]any{"url": "https://hooks.example.com/vaspro", "events": []string{"*"}})
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := webhooks.last(t)
		if req.URL.Path != base+"/endpoints" || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" ||
			req.Header.Get("X-Vaspro-Session-Id") != "11111111-1111-1111-1111-111111111111" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %s as %q (session %q) with auth %q", req.URL.Path, req.Header.Get(headerUserID),
				req.Header.Get("X-Vaspro-Session-Id"), req.Header.Get("Authorization"))
		}
	})
	t.Run("the delivery log is a read", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, base+"/deliveries?status=dead&limit=10", auth, nil)
		if status != http.StatusOK || webhooks.last(t).URL.RawQuery != "status=dead&limit=10" {
			t.Fatalf("got %d, forwarded query %q", status, webhooks.last(t).URL.RawQuery)
		}
	})
	t.Run("validated against webhooks' spec before webhooks sees it", func(t *testing.T) {
		before := webhooks.count()
		for name, c := range map[string]struct {
			method, path string
			body         any
		}{
			"an endpoint with no events": {http.MethodPost, base + "/endpoints", map[string]any{"url": "https://hooks.example.com/x"}},
			"an unknown field":           {http.MethodPost, base + "/endpoints", map[string]any{"url": "https://h.example.com", "events": []string{"*"}, "secret": "mine"}},
			"an unknown delivery status": {http.MethodGet, base + "/deliveries?status=lost", nil},
			"a page larger than 100":     {http.MethodGet, base + "/deliveries?limit=500", nil},
		} {
			headers := map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kw-" + name}
			if status, body := send(t, gw, c.method, c.path, headers, c.body); status != http.StatusBadRequest {
				t.Errorf("%s: got %d %v", name, status, body)
			}
		}
		if webhooks.count() != before {
			t.Fatal("an invalid request reached webhooks")
		}
	})
	t.Run("a write without an Idempotency-Key is refused at the edge", func(t *testing.T) {
		before := webhooks.count()
		status, body := send(t, gw, http.MethodPost, base+"/endpoints/"+uuid.NewString()+"/verification", auth, nil)
		if status != http.StatusBadRequest || webhooks.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("no session is 401 and never reaches webhooks", func(t *testing.T) {
		before := webhooks.count()
		status, body := send(t, gw, http.MethodGet, base+"/endpoints", nil, nil)
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || webhooks.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("webhooks paths never fall through to identity", func(t *testing.T) {
		before := identity.count()
		status, _ := send(t, gw, http.MethodGet, "/v1/webhooks/not-an-operation", auth, nil)
		if status == http.StatusOK || identity.count() != before {
			t.Fatalf("got %d, identity called %d times", status, identity.count()-before)
		}
	})
}

// TestGatewayBackends_Contacts: contacts' API behind the session and its
// spec (task 6.2); its download links are public, the signed token in
// the path their credential.
func TestGatewayBackends_Contacts(t *testing.T) {
	identity, accounts, contacts := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), contacts)
	base := "/v1/contacts/tenants/" + uuid.NewString()

	t.Run("a contact is added with the session's user, not the token or a spoofed user", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodPost, base+"/contacts",
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kc1", headerUserID: "33333333-3333-3333-3333-333333333333"},
			map[string]any{"phone": "0700000001"})
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := contacts.last(t)
		if req.URL.Path != base+"/contacts" || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %s as %q with auth %q", req.URL.Path, req.Header.Get(headerUserID), req.Header.Get("Authorization"))
		}
	})
	t.Run("a null attribute (removing it) passes the spec", func(t *testing.T) {
		status, body := send(t, gw, http.MethodPatch, base+"/contacts/"+uuid.NewString(),
			map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kc-null"},
			map[string]any{"attributes": map[string]any{"visits": nil, "county": "Nairobi"}})
		if status != http.StatusOK {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("validated against contacts' spec before contacts sees it", func(t *testing.T) {
		before := contacts.count()
		for name, c := range map[string]struct {
			method, path string
			body         any
		}{
			"a contact with no number":     {http.MethodPost, base + "/contacts", map[string]any{"first_name": "Ann"}},
			"an import of a PDF":           {http.MethodPost, base + "/imports", map[string]any{"file_name": "a.pdf", "content_type": "application/pdf"}},
			"an attribute key in capitals": {http.MethodPost, base + "/attribute-definitions", map[string]any{"key": "County", "label": "County", "type": "text"}},
			"a page larger than 100":       {http.MethodGet, base + "/contacts?limit=500", nil},
		} {
			headers := map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": "kc-" + name}
			if status, body := send(t, gw, c.method, c.path, headers, c.body); status != http.StatusBadRequest {
				t.Errorf("%s: got %d %v", name, status, body)
			}
		}
		if contacts.count() != before {
			t.Fatal("an invalid request reached contacts")
		}
	})
	t.Run("no session is 401 and never reaches contacts", func(t *testing.T) {
		before := contacts.count()
		status, body := send(t, gw, http.MethodGet, base+"/contacts", nil, nil)
		if status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || contacts.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("a download link needs no session, and a spoofed user is stripped", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodGet, "/v1/contacts/downloads/abc.def", map[string]string{headerUserID: "33333333-3333-3333-3333-333333333333"}, nil)
		if status != http.StatusOK {
			t.Fatalf("got %d", status)
		}
		req := contacts.last(t)
		if req.URL.Path != "/v1/contacts/downloads/abc.def" || req.Header.Get(headerUserID) != "" {
			t.Fatalf("forwarded %s as user %q", req.URL.Path, req.Header.Get(headerUserID))
		}
	})
	if identity.count() != 0 {
		t.Fatal("a contacts request fell through to identity")
	}
}

// TestGatewayBackends_PreferencePage: the preference page /p/ (task 6.4)
// reaches contacts with no session and a spoofed user stripped, like
// /pay/; its public API passes the spec with no session, and the page's
// token never reaches the gateway's log.
func TestGatewayBackends_PreferencePage(t *testing.T) {
	identity, accounts, contacts := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	var logs bytes.Buffer
	gw := newBackendsGatewayWithLog(t, slog.New(slog.NewJSONHandler(&logs, nil)), identity, accounts, fakeSessions{},
		newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), contacts)
	token := "Ab3dE5gH7jK9" // gitleaks:allow -- a made-up preference token; the recording backend never checks it
	spoof := map[string]string{headerUserID: "33333333-3333-3333-3333-333333333333"}

	if status, _ := send(t, gw, http.MethodGet, "/p/"+token, spoof, nil); status != http.StatusOK {
		t.Fatalf("the page: %d", status)
	}
	if req := contacts.last(t); req.URL.Path != "/p/"+token || req.Header.Get(headerUserID) != "" {
		t.Fatalf("forwarded %s with user %q", req.URL.Path, req.Header.Get(headerUserID))
	}
	if status, _ := send(t, gw, http.MethodGet, "/p/static/preferences.js", nil, nil); status != http.StatusOK || contacts.last(t).URL.Path != "/p/static/preferences.js" {
		t.Fatalf("the script: %d", status)
	}
	if status, body := send(t, gw, http.MethodGet, "/v1/contacts/preferences/"+token, nil, nil); status != http.StatusOK {
		t.Fatalf("the public API: %d %v", status, body)
	}
	if status, body := send(t, gw, http.MethodPut, "/v1/contacts/preferences/"+token, map[string]string{"Idempotency-Key": "p1"},
		map[string]any{"channels": map[string]bool{"sms": false}}); status != http.StatusOK {
		t.Fatalf("a change: %d %v", status, body)
	}
	before := contacts.count()
	if status, _ := send(t, gw, http.MethodPut, "/v1/contacts/preferences/"+token, map[string]string{"Idempotency-Key": "p2"},
		map[string]any{"channels": map[string]bool{"email": false}}); status != http.StatusBadRequest || contacts.count() != before {
		t.Fatalf("a channel the page doesn't offer: %d", status)
	}
	if status, _ := send(t, gw, http.MethodPost, "/v1/contacts/tenants/"+uuid.NewString()+"/consent-lookups", map[string]string{"Idempotency-Key": "p3"},
		map[string]any{"phone": "0700000001"}); status != http.StatusUnauthorized || contacts.count() != before {
		t.Fatalf("a consent lookup still needs a session: %d", status)
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("the token reached the gateway's log")
	}
}

// TestGatewayBackends_Messaging: /v1/messaging (task 7.2) reaches
// messaging with the session's user, validated against messaging's spec;
// a 1,000-message batch passes the body limit. The API-client path is
// TestSessionOrClient's.
func TestGatewayBackends_Messaging(t *testing.T) {
	identity, accounts, messaging := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), messaging)
	base := "/v1/messaging/tenants/" + uuid.NewString()
	auth := func(key string) map[string]string {
		return map[string]string{"Authorization": "Bearer sess_good", "Idempotency-Key": key, headerClientID: "spoofed"}
	}

	t.Run("a send reaches messaging with the session's user and no spoofed client", func(t *testing.T) {
		status, _ := send(t, gw, http.MethodPost, base+"/messages", auth("km1"),
			map[string]any{"to": "0700000001", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional"})
		if status != http.StatusOK {
			t.Fatalf("got status %d", status)
		}
		req := messaging.last(t)
		if req.URL.Path != base+"/messages" || req.Header.Get(headerUserID) != "22222222-2222-2222-2222-222222222222" ||
			req.Header.Get(headerClientID) != "" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded %s, user %q, client %q", req.URL.Path, req.Header.Get(headerUserID), req.Header.Get(headerClientID))
		}
	})
	t.Run("validated against messaging's spec before messaging sees it", func(t *testing.T) {
		before := messaging.count()
		for name, c := range map[string]struct {
			path string
			body any
		}{
			"no text":            {base + "/messages", map[string]any{"to": "0700000001", "sender_id": "VASPRO", "purpose": "transactional"}},
			"an unknown purpose": {base + "/messages", map[string]any{"to": "0700000001", "sender_id": "VASPRO", "text": "x", "purpose": "marketing"}},
			"an unknown field":   {base + "/messages", map[string]any{"to": "0700000001", "sender_id": "VASPRO", "text": "x", "purpose": "transactional", "dlr_url": "https://client.example.test/dlr"}},
			"an empty batch":     {base + "/message-batches", map[string]any{"sender_id": "VASPRO", "purpose": "promotional", "messages": []any{}}},
			"a campaign with an unknown field": {base + "/campaigns", map[string]any{"name": "N", "sender_id": "VASPRO", "text": "x", "purpose": "transactional",
				"audience": map[string]any{"type": "group", "id": uuid.NewString()}, "dlr_url": "https://client.example.test/dlr"}},
			"a campaign with an unknown audience": {base + "/campaigns", map[string]any{"name": "N", "sender_id": "VASPRO", "text": "x", "purpose": "transactional",
				"audience": map[string]any{"type": "list", "id": uuid.NewString()}}},
			"a campaign paced at 6,001": {base + "/campaigns", map[string]any{"name": "N", "sender_id": "VASPRO", "text": "x", "purpose": "transactional",
				"audience": map[string]any{"type": "group", "id": uuid.NewString()}, "pace": 6001}},
			"an upload of another type": {base + "/recipient-uploads", map[string]any{"file_name": "r.png", "content_type": "image/png"}},
		} {
			if status, body := send(t, gw, http.MethodPost, c.path, auth("km-"+name), c.body); status != http.StatusBadRequest {
				t.Errorf("%s: got %d %v", name, status, body)
			}
		}
		if messaging.count() != before {
			t.Fatal("an invalid request reached messaging")
		}
	})
	t.Run("a campaign and its upload reach messaging", func(t *testing.T) {
		for _, c := range []struct {
			path string
			body any
		}{
			{base + "/campaigns", map[string]any{"name": "November", "sender_id": "VASPRO", "text": "Karibu", "purpose": "promotional",
				"audience": map[string]any{"type": "segment", "id": uuid.NewString()}, "on_shortfall": "send_partial", "pace": 120}},
			{base + "/campaigns/" + uuid.NewString() + "/cancellation", nil},
			{base + "/recipient-uploads", map[string]any{"file_name": "november.csv", "content_type": "text/csv"}},
			{base + "/recipient-uploads/" + uuid.NewString() + "/confirmation", nil},
		} {
			if status, body := send(t, gw, http.MethodPost, c.path, auth("kc-"+c.path), c.body); status != http.StatusOK {
				t.Errorf("%s: %d %v", c.path, status, body)
			} else if messaging.last(t).URL.Path != c.path {
				t.Errorf("forwarded %s", messaging.last(t).URL.Path)
			}
		}
	})
	t.Run("a batch of 1,000 long messages passes the body limit", func(t *testing.T) {
		msgs := make([]any, 1000)
		long := strings.Repeat("ê", 1000) // 2 bytes each in UTF-8: about 2 MB in all
		for i := range msgs {
			msgs[i] = map[string]any{"to": "0700000001", "text": long}
		}
		status, body := send(t, gw, http.MethodPost, base+"/message-batches", auth("kb1"),
			map[string]any{"sender_id": "VASPRO", "purpose": "transactional", "messages": msgs})
		if status != http.StatusOK {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("no credential is 401 and never reaches messaging", func(t *testing.T) {
		before := messaging.count()
		if status, body := send(t, gw, http.MethodGet, base+"/messages", nil, nil); status != http.StatusUnauthorized || body["code"] != "AUTH-4010" || messaging.count() != before {
			t.Fatalf("got %d %v", status, body)
		}
	})
	t.Run("never falls through to identity", func(t *testing.T) {
		before := identity.count()
		send(t, gw, http.MethodGet, base+"/limits", auth(""), nil)
		if identity.count() != before {
			t.Fatal("a messaging route reached identity")
		}
	})
}

// TestGatewayBackends_MessagingReports (task 7.9): the SMS engine's
// delivery reports reach messaging with no session, no token and no
// Idempotency-Key, carrying the connection's address; a spoofed user or
// address is replaced; the path token isn't logged; and the other
// messaging routes still need a credential.
func TestGatewayBackends_MessagingReports(t *testing.T) {
	identity, accounts, messaging := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	var logs bytes.Buffer
	gw := newBackendsGatewayWithLog(t, slog.New(slog.NewJSONHandler(&logs, nil)), identity, accounts, fakeSessions{},
		newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), messaging)
	const clientIPHeader = "X-Vaspro-Client-Ip"
	token := strings.Repeat("c4", 32) // gitleaks:allow -- a made-up path token; the recording backend never checks it
	path := "/v1/messaging/dlr/kannel_v3/" + token
	spoof := map[string]string{clientIPHeader: "196.201.214.200", headerUserID: "33333333-3333-3333-3333-333333333333"}

	query := "?type=1&message_id=100000000000042&MSISDN=254700000003&dlrvalue=id%3AA+stat%3ADELIVRD+err%3A000&from=TESTSENDER&usr=AIRTEL_TRX"
	if status, body := send(t, gw, http.MethodGet, path+query, spoof, nil); status != http.StatusOK {
		t.Fatalf("GET: %d %v", status, body)
	}
	req := messaging.last(t)
	if req.URL.Path != path || req.URL.RawQuery != query[1:] || req.Header.Get(clientIPHeader) != "192.0.2.1" || req.Header.Get(headerUserID) != "" {
		t.Fatalf("forwarded %s?%s, client IP %q, user %q", req.URL.Path, req.URL.RawQuery, req.Header.Get(clientIPHeader), req.Header.Get(headerUserID))
	}

	form := httptest.NewRequest(http.MethodPost, path, strings.NewReader("type=2&message_id=100000000000042&dlrvalue=stat%3AUNDELIV"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, form)
	if rec.Code != http.StatusOK || messaging.last(t).Method != http.MethodPost {
		t.Fatalf("POST with no Idempotency-Key: %d %s", rec.Code, rec.Body.String())
	}

	if status, _ := send(t, gw, http.MethodGet, "/v1/messaging/dlr/kannel_v3/not-a-token?type=1", nil, nil); status != http.StatusBadRequest {
		t.Fatalf("a malformed token reached messaging: %d", status)
	}
	if status, _ := send(t, gw, http.MethodGet, "/v1/messaging/tenants/"+uuid.NewString()+"/messages", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("listing messages with no credential: %d", status)
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("the path token is in the gateway's log")
	}
}

// TestGatewayBackends_PaymentsClients (task 8.2c): payments' top-ups and
// checkout links take an API client's token with the scope the spec
// names, and the client, its account and its environment are forwarded;
// the dashboard's other payments operations still take sessions only.
func TestGatewayBackends_PaymentsClients(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := newTestJWKSServer(t, "kid-1", pub)
	identity := &recordingBackend{}
	identity.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			resp, err := http.Get(jwks.URL) //nolint:gosec,noctx // the test's own JWKS server
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, resp.Body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(identity.Close)
	accounts, ledger, payments := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	gw := newBackendsGateway(t, identity, accounts, fakeSessions{}, ledger, payments)

	tenant := "0193a5f2-0000-7000-8000-000000000001"
	token := func(scope string) string {
		o := defaultTokenOpts("kid-1")
		o.clientID, o.tenantID, o.scope, o.environment, o.ipAllowlist = "client-9", tenant, scope, "sandbox", "192.0.2.0/24"
		return signTestToken(t, priv, o)
	}
	topups := "/v1/payments/tenants/" + tenant + "/topups"
	body := map[string]any{"amount_minor": 10000, "payer_phone": "+254700000001"}
	auth := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "Idempotency-Key": uuid.NewString(), headerClientID: "spoofed"}
	}

	t.Run("payments:topup reaches payments as the client, in sandbox", func(t *testing.T) {
		status, got := send(t, gw, http.MethodPost, topups, auth(token("payments:topup")), body)
		if status != http.StatusOK {
			t.Fatalf("%d %v", status, got)
		}
		req := payments.last(t)
		if req.Header.Get(headerClientID) != "client-9" || req.Header.Get("X-Vaspro-Tenant-Id") != tenant ||
			req.Header.Get("X-Vaspro-Environment") != "sandbox" || req.Header.Get("Authorization") != "" {
			t.Fatalf("forwarded client %q tenant %q env %q auth %q", req.Header.Get(headerClientID),
				req.Header.Get("X-Vaspro-Tenant-Id"), req.Header.Get("X-Vaspro-Environment"), req.Header.Get("Authorization"))
		}
	})
	for name, c := range map[string]struct {
		method, path, scope string
		body                any
	}{
		"a top-up without payments:topup":           {http.MethodPost, topups, "payments:checkout", body},
		"a link without payments:checkout":          {http.MethodPost, "/v1/payments/tenants/" + tenant + "/checkout-links", "payments:topup", map[string]any{"amount_minor": 10000}},
		"a session-only operation (top-up details)": {http.MethodGet, "/v1/payments/tenants/" + tenant + "/topup-details", "payments:topup payments:checkout", nil},
	} {
		t.Run(name+" is AUTH-4014, never reaching payments", func(t *testing.T) {
			before := payments.count()
			status, got := send(t, gw, c.method, c.path, auth(token(c.scope)), c.body)
			if status != http.StatusForbidden || got["code"] != "AUTH-4014" || payments.count() != before {
				t.Fatalf("%d %v", status, got)
			}
		})
	}
}

// TestGatewayBackends_Notices: the gateway answers GET /v1/notices
// itself, for a signed-in user (task 8.1, ADR 0015). Nothing is
// deprecated in the specs today, so the list is empty.
func TestGatewayBackends_Notices(t *testing.T) {
	identity, accounts := newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions)

	status, body := send(t, gw, http.MethodGet, "/v1/notices", map[string]string{"Authorization": "Bearer sess_good"}, nil)
	if list, ok := body["notices"].([]any); status != http.StatusOK || !ok || len(list) != 0 {
		t.Fatalf("got %d %v", status, body)
	}
	if status, _ := send(t, gw, http.MethodGet, "/v1/notices", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("no session: %d", status)
	}
	if identity.count() != 0 {
		t.Fatal("the gateway forwarded /v1/notices to identity")
	}
}

// TestGatewayBackends_CORS: the portal calls the gateway from its own
// origin (task 8.3, OQ-40). Only the configured origins get CORS
// headers, on every /v1 route; a preflight is answered before any
// credential is asked for; the headers a page needs to read are exposed.
func TestGatewayBackends_CORS(t *testing.T) {
	backendsConfig = func(c *Config) { c.CORSOrigins = []string{"https://portal.example.test", "http://localhost:5173"} }
	defer func() { backendsConfig = nil }()
	identity, accounts, messaging := newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)
	sessions := fakeSessions{"sess_good": {"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}}
	gw := newBackendsGateway(t, identity, accounts, sessions, newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t), messaging)
	path := "/v1/messaging/tenants/" + uuid.NewString() + "/messages"

	preflight := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, path, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "authorization, content-type, idempotency-key")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec
	}
	rec := preflight("https://portal.example.test")
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://portal.example.test" ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Idempotency-Key") ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "PATCH") || rec.Header().Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("preflight %d %v", rec.Code, rec.Header())
	}
	if messaging.count() != 0 {
		t.Fatal("the preflight reached messaging")
	}
	if rec := preflight("https://evil.example.test"); rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("an unlisted origin got %v", rec.Header())
	}

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Authorization", "Bearer sess_good")
	rec = httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" || rec.Header().Get("Access-Control-Allow-Credentials") != "" ||
		!strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Retry-After") ||
		!strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Sunset") {
		t.Fatalf("a call from the portal: %v", rec.Header())
	}
	if rec := httptest.NewRecorder(); true {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Origin", "http://localhost:5173")
		gw.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("Access-Control-Allow-Origin") == "" {
			t.Fatalf("a refusal must still carry CORS headers, so the page can read it: %d %v", rec.Code, rec.Header())
		}
	}
}

// TestGatewayBackends_NoCORSByDefault: with no origins configured the
// gateway sends no CORS headers.
func TestGatewayBackends_NoCORSByDefault(t *testing.T) {
	identity, accounts := newRecordingBackend(t), newRecordingBackend(t)
	gw := newBackendsGateway(t, identity, accounts, fakeSessions{})
	req := httptest.NewRequest(http.MethodGet, "/v1/notices", nil)
	req.Header.Set("Origin", "https://portal.example.test")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS with no origins configured: %v", rec.Header())
	}
}

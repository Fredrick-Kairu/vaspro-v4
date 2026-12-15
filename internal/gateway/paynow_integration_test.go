//go:build integration

package gateway

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/daraja"
)

// TestGateway_PayNow_EndToEnd: Pay now through the real services (task
// 9.7-2). An issued invoice of KES 352.64 and its link are in billing;
// billing's sweeper posts the issue to the ledger. The payer opens the
// link through the gateway (payments asks billing over gRPC), pays
// KES 353 by STK (Daraja's fake, called back through the gateway),
// payments credits the receivable and tells billing on the bus, billing
// marks the invoice paid and sends the 0.36 over to the main wallet; the
// link then says paid.
func TestGateway_PayNow_EndToEnd(t *testing.T) {
	ctx := context.Background()
	root := repoRoot(t)
	smtp := startFakeSMTPServer(t)
	rail := daraja.New(gateDaraja)
	t.Cleanup(rail.Close)
	natsURL := testkit.StartNATSURL(t)
	packsDir := filepath.Join(root, "packs")
	identityGRPC, accountsGRPC, ledgerGRPC, billingGRPC := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)
	ledgerHTTP, paymentsHTTP, billingHTTP := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)
	dsn := func(schema string) string {
		pg := testkit.StartPostgres(t, testkit.WithMigrations(filepath.Join(root, "migrations", schema)))
		return pg.DSN() + "&search_path=" + schema + ",public"
	}

	identityURL := startRealIdentityWithLogs(t, smtp.Addr(), nil, "IDENTITY_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "IDENTITY_GRPC_ADDR="+identityGRPC)
	ledgerDSN := dsn("ledger")
	startService(t, "ledger", ledgerHTTP,
		"LEDGER_DATABASE_URL="+ledgerDSN, "LEDGER_NATS_URL="+natsURL, "LEDGER_HTTP_ADDR="+ledgerHTTP,
		"LEDGER_GRPC_ADDR="+ledgerGRPC, "LEDGER_IDENTITY_GRPC_ADDR="+identityGRPC, "LEDGER_ACCOUNTS_GRPC_ADDR="+accountsGRPC,
		"LEDGER_PACKS_DIR="+packsDir)
	r := newGateGateway(t, gateBackends{identity: identityURL, ledger: "http://" + ledgerHTTP, payments: "http://" + paymentsHTTP,
		accounts: "http://127.0.0.1:1", webhooks: "http://127.0.0.1:1"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	gw := httptest.NewServer(r)
	t.Cleanup(gw.Close)

	billingDSN := dsn("billing")
	startService(t, "billing", billingHTTP,
		"BILLING_DATABASE_URL="+billingDSN, "BILLING_NATS_URL="+natsURL, "BILLING_HTTP_ADDR="+billingHTTP, "BILLING_GRPC_ADDR="+billingGRPC,
		"BILLING_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "BILLING_IDENTITY_GRPC_ADDR="+identityGRPC, "BILLING_LEDGER_GRPC_ADDR="+ledgerGRPC,
		"BILLING_PACKS_DIR="+packsDir, "BILLING_PAY_BASE_URL=https://pay.example.test", "BILLING_DASHBOARD_URL=https://dashboard.example.test", "BILLING_POST_INTERVAL=200ms",
		"BILLING_SMTP_ADDR=127.0.0.1:1", "BILLING_EMAIL_FROM=billing@vaspro.example.test",
		"BILLING_STREAM_RETRY=200ms")
	paymentsDSN, paymentsKMS := dsn("payments"), randomBase64Key(t)
	startService(t, "payments", paymentsHTTP,
		"PAYMENTS_DATABASE_URL="+paymentsDSN, "PAYMENTS_NATS_URL="+natsURL, "PAYMENTS_HTTP_ADDR="+paymentsHTTP,
		"PAYMENTS_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "PAYMENTS_IDENTITY_GRPC_ADDR="+identityGRPC,
		"PAYMENTS_LEDGER_GRPC_ADDR="+ledgerGRPC, "PAYMENTS_BILLING_GRPC_ADDR="+billingGRPC,
		"PAYMENTS_PACKS_DIR="+packsDir, "PAYMENTS_REDIS_URL="+testkit.StartRedisURL(t),
		"DARAJA_BASE_URL="+rail.URL(), "PAYMENTS_CREDENTIALS_KMS_KEY="+paymentsKMS,
		"PAYMENTS_CALLBACK_BASE_URL="+gw.URL, "PAYMENTS_CALLBACK_SECRET="+randomBase64Key(t),
		"PAYMENTS_DARAJA_CALLBACK_CIDRS=127.0.0.1/32", "PAYMENTS_CHECKOUT_SECRET="+randomBase64Key(t),
		"PAYMENTS_SWEEP_INTERVAL=500ms")
	signUpVerifySetPasswordAndSignIn(t, r, smtp, "ops1@example.com")
	runVasproCLI(t, identityURL, "identity", "grant-staff", "-by", "paynow-test", "ops1@example.com")
	setUpPaybill(t, root, paymentsDSN, paymentsKMS, identityGRPC, rail.URL())

	// An issued usage invoice with VAT still owed, and its link, as billing
	// would have them.
	billing, err := pgxpool.New(ctx, billingDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(billing.Close)
	tenant, invoice := uuid.New(), uuid.New()
	token := strings.Repeat("Pq", 21) + "r"
	hash := sha256.Sum256([]byte(token))
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name)
		  VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@example.com', 'Example Ltd')`, []any{tenant}},
		{`INSERT INTO invoices (id, tenant_id, kind, source_key, country_code, currency, bill_to)
		  VALUES ($1, $2, 'recurring', 'recurring:2026-12-01', 'KE', 'KES', '{"name": "Example Ltd"}')`, []any{invoice, tenant}},
		{`INSERT INTO invoice_lines (id, invoice_id, tenant_id, line_no, item_type, description, unit_price_minor, net_minor,
		  tax_code, tax_minor, revenue_code) VALUES (gen_random_uuid(), $1, $2, 1, 'asset', 'Sender ID ACME', 30400, 30400, 'VAT', 4864, 'sender_id')`,
			[]any{invoice, tenant}},
		{`UPDATE invoices SET status = 'issued', number = 'VKE-INV-000001', issued_at = now(), etims_status = 'pending',
		  subtotal_minor = 30400, tax_minor = 4864, total_minor = 35264 WHERE id = $1`, []any{invoice}},
		{`INSERT INTO pay_links (id, invoice_id, tenant_id, token_hash, status, expires_at) VALUES (gen_random_uuid(), $1, $2, $3, 'active', now() + interval '30 days')`,
			[]any{invoice, tenant, hash[:]}},
	} {
		if _, err := billing.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("%s: %v", st.sql, err)
		}
	}
	scalar := func(pool *pgxpool.Pool, sql string, args ...any) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			return ""
		}
		return s
	}
	eventually(t, "billing's sweeper to post the issue", 20*time.Second, func() bool {
		return scalar(billing, `SELECT coalesce(ledger_transaction_id::text, '') FROM invoices WHERE id = $1`, invoice) != ""
	})

	page := func() string {
		resp, err := http.Get(gw.URL + "/pay/i/" + token) //nolint:gosec,noctx // the test's own gateway
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	if body := page(); !strings.Contains(body, "Invoice VKE-INV-000001") || !strings.Contains(body, "353.00 KES") || !strings.Contains(body, "Sender ID ACME") {
		t.Fatalf("the page: %s", body)
	}
	status, paid := gwDoJSON(t, r, http.MethodPost, "/v1/payments/invoice-checkout/"+token+"/payments", "",
		map[string]any{"payer_phone": "+" + daraja.SandboxMSISDN}, "pay-now-1")
	if status != http.StatusCreated {
		t.Fatalf("pay: %d %v", status, paid)
	}
	rail.Wait()
	eventually(t, "billing to record the payment", 30*time.Second, func() bool {
		return scalar(billing, `SELECT status::text FROM invoices WHERE id = $1`, invoice) == "paid"
	})
	if got := scalar(billing, `SELECT source || ':' || amount_minor FROM invoice_payments WHERE invoice_id = $1`, invoice); got != "pay_now:35264" {
		t.Fatalf("the payment %q", got)
	}
	if !strings.Contains(page(), "This invoice is paid.") {
		t.Fatal("the link still takes payments")
	}
	_, got := gwDoJSON(t, r, http.MethodGet, "/v1/payments/invoice-checkout/"+token+"/payments/"+paid["payment_id"].(string), "", nil, "")
	if got["status"] != "succeeded" {
		t.Fatalf("the payment's status %v", got)
	}

	// The ledger: the receivable back to 0, the 0.36 in the main wallet.
	ledger, err := pgxpool.New(ctx, ledgerDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ledger.Close)
	eventually(t, "the excess in the main wallet", 20*time.Second, func() bool {
		return scalar(ledger, `SELECT b.balance_minor::text FROM balances b JOIN accounts a ON a.id = b.account_id
			WHERE a.tenant_id = $1 AND a.type = 'main_wallet'`, tenant) == "36"
	})
	if got := scalar(ledger, `SELECT b.balance_minor::text FROM balances b JOIN accounts a ON a.id = b.account_id
		WHERE a.tenant_id = $1 AND a.type = 'receivable'`, tenant); got != "0" {
		t.Fatalf("the receivable %s, want 0", got)
	}
}

//go:build integration

package grpc_test

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	billinggrpc "github.com/Fredrick-Kairu/vaspro-v4/internal/billing/grpc"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/billingdeps"
)

// TestResolvePayLink_OverGRPC: payments' question for the Pay now page
// (task 9.7-2): a live link's invoice in full, a link that isn't live
// with nothing of its invoice, a malformed token INVALID_ARGUMENT.
func TestResolvePayLink_OverGRPC(t *testing.T) {
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/billing"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE billing_app LOGIN PASSWORD 'billing_app'; GRANT billing_service TO billing_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	accounts := billingdeps.NewAccounts()
	svc := app.New(app.Deps{Pool: pool, Clock: clock.NewFake(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)),
		Packs: map[string]*packs.Pack{"KE": ke}, Accounts: accounts, Identity: billingdeps.NewIdentity(), Ledger: billingdeps.NewLedger(),
		PayBaseURL: "https://pay.example.test"})

	tenant, invoice, manager := uuid.New(), uuid.New(), uuid.New()
	accounts.AddMember(tenant, manager, app.PermBillingManage)
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO billing.billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name)
		  VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@example.com', 'Example Ltd')`, []any{tenant}},
		{`INSERT INTO billing.invoices (id, tenant_id, kind, source_key, country_code, currency, bill_to)
		  VALUES ($1, $2, 'recurring', 'recurring:x', 'KE', 'KES', '{"name": "Example Ltd"}')`, []any{invoice, tenant}},
		{`INSERT INTO billing.invoice_lines (id, invoice_id, tenant_id, line_no, item_type, description, unit_price_minor, net_minor,
		  tax_code, tax_minor, revenue_code)
		  VALUES (gen_random_uuid(), $1, $2, 1, 'asset', 'USSD code *384*1#', 100000, 100000, 'VAT', 16000, 'ussd')`, []any{invoice, tenant}},
		{`UPDATE billing.invoices SET status = 'issued', number = 'VKE-INV-000001', issued_at = '2026-12-01T00:00:00Z',
		  etims_status = 'pending', subtotal_minor = 100000, tax_minor = 16000, total_minor = 116000 WHERE id = $1`, []any{invoice}},
	} {
		if _, err := pg.Pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("%s: %v", st.sql, err)
		}
	}
	link, err := svc.CreateInvoicePayLink(ctx, manager, tenant, invoice)
	if err != nil {
		t.Fatal(err)
	}
	token := link.URL[strings.LastIndex(link.URL, "/")+1:]

	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	billinggrpc.Register(srv, svc, slog.Default())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := billingv1.NewBillingServiceClient(conn)

	got, err := client.ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: token})
	if err != nil || got.GetState() != billingv1.PayLinkState_PAY_LINK_STATE_LIVE || got.GetInvoiceId() != invoice.String() ||
		got.GetTenantId() != tenant.String() || got.GetNumber() != "VKE-INV-000001" || got.GetOutstandingMinor() != 116000 ||
		got.GetCredits() != "receivable" || got.GetBillToName() != "Example Ltd" || got.GetBillingEmail() != "billing@example.com" || len(got.GetLines()) != 1 ||
		got.GetLines()[0].GetQuantity() != "1" || got.GetDueAtUnix() != 0 || got.GetLinkId() == "" {
		t.Fatalf("live: %v, %v", got, err)
	}
	got, err = client.ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: strings.Repeat("A", 43)})
	if err != nil || got.GetState() != billingv1.PayLinkState_PAY_LINK_STATE_UNKNOWN || got.GetInvoiceId() != "" {
		t.Fatalf("unknown: %v, %v", got, err)
	}
	if _, err := svc.CreateInvoicePayLink(ctx, manager, tenant, invoice); err != nil {
		t.Fatal(err)
	}
	got, err = client.ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: token})
	if err != nil || got.GetState() != billingv1.PayLinkState_PAY_LINK_STATE_REVOKED || got.GetNumber() != "" || got.GetOutstandingMinor() != 0 {
		t.Fatalf("revoked: %v, %v", got, err)
	}
	if _, err := client.ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed: %v", err)
	}
}

// TestSourceInvoices_OverGRPC: applications' calls (task 10.5, OQ-54): a
// source's one-off invoice issued once, then cleared by a lapse's credit
// note; the refusals mapped.
func TestSourceInvoices_OverGRPC(t *testing.T) {
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/billing"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE billing_app LOGIN PASSWORD 'billing_app'; GRANT billing_service TO billing_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(app.Deps{Pool: pool, Clock: clock.NewFake(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)),
		Packs: map[string]*packs.Pack{"KE": ke}, Accounts: billingdeps.NewAccounts(), Identity: billingdeps.NewIdentity(),
		Ledger: billingdeps.NewLedger(), PayBaseURL: "https://pay.example.test"})
	if err := svc.SyncNumberSeries(ctx); err != nil {
		t.Fatal(err)
	}
	tenant := uuid.New()
	if _, err := pg.Pool.Exec(ctx, `INSERT INTO billing.billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name)
		VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@example.com', 'Example Ltd')`, tenant); err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	billinggrpc.Register(srv, svc, slog.Default())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := billingv1.NewBillingServiceClient(conn)

	key := "application_item:" + uuid.NewString()
	req := &billingv1.IssueSourceInvoiceRequest{TenantId: tenant.String(), SourceKey: key, Description: "Shortcode 29001: setup fee",
		AmountMinor: 500000, PricesIncludeTax: true, RevenueCode: "shortcode", Currency: "KES", PaymentTermsDays: 7}
	first, err := client.IssueSourceInvoice(ctx, req)
	if err != nil || first.GetNumber() != "VKE-INV-000001" {
		t.Fatalf("issued %v, %v", first, err)
	}
	again, err := client.IssueSourceInvoice(ctx, req)
	if err != nil || again.GetInvoiceId() != first.GetInvoiceId() {
		t.Fatalf("issued again %v, %v", again, err)
	}
	for name, c := range map[string]struct {
		req  *billingv1.IssueSourceInvoiceRequest
		code codes.Code
	}{
		"a malformed account": {&billingv1.IssueSourceInvoiceRequest{TenantId: "nope"}, codes.InvalidArgument},
		"nothing to charge":   {&billingv1.IssueSourceInvoiceRequest{TenantId: tenant.String(), SourceKey: "application_item:" + uuid.NewString(), Description: "x", RevenueCode: "shortcode", Currency: "KES", PaymentTermsDays: 7}, codes.InvalidArgument},
		"no billing profile":  {&billingv1.IssueSourceInvoiceRequest{TenantId: uuid.NewString(), SourceKey: "application_item:" + uuid.NewString(), Description: "x", AmountMinor: 1, RevenueCode: "shortcode", Currency: "KES", PaymentTermsDays: 7}, codes.FailedPrecondition},
	} {
		if _, err := client.IssueSourceInvoice(ctx, c.req); status.Code(err) != c.code {
			t.Errorf("%s: %v, want %s", name, err, c.code)
		}
	}

	note, err := client.CreditSourceInvoice(ctx, &billingv1.CreditSourceInvoiceRequest{TenantId: tenant.String(), SourceKey: key, Reason: "Payment window lapsed"})
	if err != nil || note.GetCreditNoteId() == "" {
		t.Fatalf("credited %v, %v", note, err)
	}
	if _, err := client.CreditSourceInvoice(ctx, &billingv1.CreditSourceInvoiceRequest{TenantId: tenant.String(),
		SourceKey: "application_item:" + uuid.NewString(), Reason: "x"}); status.Code(err) != codes.NotFound {
		t.Errorf("an unknown source: %v", err)
	}
	paid := "application_item:" + uuid.NewString()
	req.SourceKey = paid
	inv, err := client.IssueSourceInvoice(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool.Exec(ctx, `UPDATE billing.invoices SET paid_minor = 100, status = 'partially_paid' WHERE id = $1`, inv.GetInvoiceId()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreditSourceInvoice(ctx, &billingv1.CreditSourceInvoiceRequest{TenantId: tenant.String(), SourceKey: paid,
		Reason: "x"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a partly paid invoice: %v", err)
	}
}

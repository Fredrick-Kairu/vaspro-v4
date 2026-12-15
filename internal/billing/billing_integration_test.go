//go:build integration

package billing_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/objectstore"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/billingdeps"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/etims"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type env struct {
	pool    *vasdb.Pool
	super   *vasdb.Pool
	bus     *bus.Bus
	natsURL string
	ke      *packs.Pack
}

func newEnv(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../migrations/billing"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE billing_app LOGIN PASSWORD 'billing_app'; GRANT billing_service TO billing_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("billing_app", "billing_app")+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	super, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=billing,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	natsURL := testkit.StartNATSURL(t)
	b, err := bus.Connect(ctx, natsURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	ke, err := packs.Load("../../packs/schema.json", "../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return env{pool: pool, super: super, bus: b, natsURL: natsURL, ke: ke}
}

// TestService_RunsAndRelaysTheRun runs the service as production wires it
// (as a role granted billing_service): /readyz answers, and a billing
// run's billing.run_completed reaches NATS through the relay; Run seeds
// the packs' number series first, so the run's invoice is issued; and a
// tenant.created on accounts' stream becomes a billing profile (9.2).
func TestService_RunsAndRelaysTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newEnv(t)
	// KRA's fake and VASPRO's KE device, its key sealed as InitETIMSDevice
	// seals it (task 9.10a).
	kra := etims.New("P051234567X", "00", "VASPRO-OSCU-1")
	defer kra.Close()
	etimsKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32))
	kms, err := billing.ETIMSKMS(etimsKey)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := vascrypto.NewEnvelope(kms).Seal(ctx, app.ETIMSKMSKeyID, []byte(kra.CMCKey()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.super.Exec(ctx, `INSERT INTO etims_devices (country_code, tin, branch_id, device_serial, cmc_key_ciphertext, kms_key_id,
		sdc_id, initialized_by, initialized_at) VALUES ('KE', 'P051234567X', '00', 'VASPRO-OSCU-1', $1, $2, 'KRACU0100000001', gen_random_uuid(), now())`,
		sealed, app.ETIMSKMSKeyID); err != nil {
		t.Fatal(err)
	}
	e.ke.Billing.ItemCodes = map[string]string{"ussd": "KE2NTX0000001"}
	cfg := billing.Config{HTTPAddr: freeAddr(t), GRPCAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test",
		StreamRetry: 200 * time.Millisecond, PostInterval: 100 * time.Millisecond, DunningInterval: 100 * time.Millisecond,
		ETIMSBaseURL: kra.URL(), ETIMSKMSKey: etimsKey, ETIMSInterval: 100 * time.Millisecond}
	// Task 9.10b: PDFs by the fake renderer, kept in real object storage.
	objects := testkit.StartObjectStorage(t)
	cfg.ObjectStorageEndpoint, cfg.ObjectStorageAccessKey, cfg.ObjectStorageSecretKey = objects.Endpoint, objects.AccessKey, objects.SecretKey
	cfg.ObjectStorageBucket, cfg.DeliveryInterval = "billing-documents", 100*time.Millisecond
	cfg.DocumentsKMSKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, 32))
	accounts, ledger, mailer := billingdeps.NewAccounts(), billingdeps.NewLedger(), billingdeps.NewMailer()
	svc := billing.New(cfg, e.pool, e.bus, billing.Clients{Accounts: accounts, Identity: billingdeps.NewIdentity(), Ledger: ledger, Mailer: mailer,
		PDF: &billingdeps.PDF{}}, map[string]*packs.Pack{"KE": e.ke})
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + cfg.HTTPAddr + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("/readyz never answered: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	var series int
	if err := e.super.QueryRow(ctx, `SELECT count(*) FROM number_series WHERE country_code = 'KE'`).Scan(&series); err != nil || series != 3 {
		t.Fatalf("Run seeded %d of KE's 3 number series (%v)", series, err)
	}

	tenant := uuid.New()
	if _, err := e.super.Exec(ctx, `INSERT INTO billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name)
		VALUES ($1, 'KES', 'KE', 'Africa/Nairobi', 'billing@example.com', 'Example Ltd')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := e.super.Exec(ctx, `INSERT INTO billable_assets (id, tenant_id, kind, label, country_code, source_type, source_id, revenue_code,
		fee_minor, currency, prices_include_tax, status, billing_starts_on, next_bill_on)
		VALUES (gen_random_uuid(), $1, 'ussd_code', '*384*1#', 'KE', 'ussd_code', gen_random_uuid(), 'ussd', 1000000, 'KES', true,
		'active', '2026-12-01', '2026-12-01')`, tenant); err != nil {
		t.Fatal(err)
	}
	// The same pool, as the run in Run would use it; the service's relay
	// publishes what it writes.
	a := app.New(app.Deps{Pool: e.pool, Clock: clock.NewFake(time.Now()), Packs: map[string]*packs.Pack{"KE": e.ke}})
	sum, err := a.RunBilling(ctx, time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC))
	if err != nil || !sum.Ran || sum.InvoicesCreated != 1 {
		t.Fatalf("the run: %+v, %v", sum, err)
	}
	// That run had no ledger; Run's sweeper posts its invoice (task 9.6),
	// then auto-pay pays it from the main wallet (9.7).
	if _, err := e.super.Exec(ctx, `UPDATE billing_profiles SET auto_pay = true WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	ledger.SetMainWallet(tenant, 2000000)
	for deadline := time.Now().Add(10 * time.Second); ; {
		var n int
		if err := e.super.QueryRow(ctx, `SELECT count(*) FROM invoices WHERE tenant_id = $1 AND ledger_transaction_id IS NOT NULL
			AND status = 'paid'`, tenant).Scan(&n); err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run's sweeper never posted and auto-paid the invoice: %+v", ledger.Postings())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ps := ledger.Postings(); len(ps) != 2 || ps[0].Type != "invoice" || ps[1].Type != "invoice_payment" {
		t.Fatalf("postings %+v: want the issue, then the wallet payment", ps)
	}
	// Run's eTIMS loop submits the run's invoice to KRA (task 9.10a).
	for deadline := time.Now().Add(10 * time.Second); ; {
		var n int
		if err := e.super.QueryRow(ctx, `SELECT count(*) FROM invoices WHERE tenant_id = $1 AND kind = 'recurring' AND etims_status = 'accepted'`,
			tenant).Scan(&n); err == nil && n == 1 && kra.Sales() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run's eTIMS loop never submitted the invoice (%d sales)", kra.Sales())
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Task 9.8: Run's dunning loop chases an invoice delivered and due
	// yesterday: overdue, and the due date's reminder sent.
	late := uuid.New()
	if _, err := e.super.Exec(ctx, `UPDATE billing_profiles SET auto_pay = false WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := e.super.Exec(ctx, `INSERT INTO invoices (id, tenant_id, number, kind, status, source_key, country_code, currency,
		subtotal_minor, tax_minor, total_minor, bill_to, issued_at, etims_status, etims_number, etims_signature, etims_receipt, etims_invoice_no,
		delivered_at, due_at)
		VALUES ($1, $2, 'VKE-INV-777777', 'one_off', 'issued', 'one_off:late', 'KE', 'KES', 100000, 16000, 116000, '{"name":"Example Ltd"}',
		now() - interval '9 days', 'accepted', 'KRACU/777', 'SIG', '{}', 777, now() - interval '8 days', now() - interval '1 day')`, late, tenant); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		var status string
		_ = e.super.QueryRow(ctx, `SELECT status::text FROM invoices WHERE id = $1`, late).Scan(&status)
		if rs := mailer.Reminders(); status == "overdue" && len(rs) == 1 && rs[0].Number == "VKE-INV-777777" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run's dunning never chased the invoice: %s, %+v", status, mailer.Reminders())
		}
		time.Sleep(100 * time.Millisecond)
	}

	nc, err := nats.Connect(e.natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	// Task 9.10b: Run's delivery loop emails the accepted invoice with its
	// PDF, stored in the bucket, and invoice.issued reaches NATS.
	for deadline := time.Now().Add(10 * time.Second); ; {
		var key *string
		if err := e.super.QueryRow(ctx, `SELECT pdf_object_key FROM invoices WHERE tenant_id = $1 AND kind = 'recurring'
			AND delivered_at IS NOT NULL AND due_at IS NOT NULL`, tenant).Scan(&key); err == nil && key != nil {
			objects.Bucket = cfg.ObjectStorageBucket
			store, err := objectstore.New(objects)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Stat(ctx, *key); err != nil {
				t.Fatalf("the PDF isn't in the bucket: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run's delivery loop never delivered the invoice: %+v", mailer.Deliveries())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ds := mailer.Deliveries(); len(ds) != 1 || ds[0].Kind != "invoice" || ds[0].PayURL != "" {
		t.Fatalf("emails %+v: the paid invoice, with no Pay now link", ds)
	}
	issued, err := js.OrderedConsumer(ctx, "BILLING_EVENTS", jetstream.OrderedConsumerConfig{FilterSubjects: []string{"billing.invoice.issued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issued.Next(jetstream.FetchMaxWait(15 * time.Second)); err != nil {
		t.Fatalf("invoice.issued never reached NATS: %v", err)
	}

	cons, err := js.OrderedConsumer(ctx, "BILLING_EVENTS", jetstream.OrderedConsumerConfig{FilterSubjects: []string{"billing.billing.run_completed"}})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := cons.Next(jetstream.FetchMaxWait(15 * time.Second))
	if err != nil {
		t.Fatalf("billing.run_completed never reached NATS: %v", err)
	}
	var envlp platformevents.Envelope
	var data struct {
		InvoicesCreated int `json:"invoices_created"`
	}
	if err := json.Unmarshal(msg.Data(), &envlp); err != nil || envlp.Type != "billing.run_completed" {
		t.Fatalf("the event %s (%v)", msg.Data(), err)
	}
	if err := json.Unmarshal(envlp.Data, &data); err != nil || data.InvoicesCreated != 1 {
		t.Fatalf("the event's data %s (%v)", envlp.Data, err)
	}

	// accounts' stream, created after billing started: a tenant.created
	// on it becomes a billing profile.
	if err := e.bus.EnsureStream(ctx, "ACCOUNTS_EVENTS", []string{"accounts.>"}); err != nil {
		t.Fatal(err)
	}
	newTenant := uuid.New()
	accounts.SetTenant(newTenant, adapters.Tenant{CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi", BillingEmail: "billing@new.example"})
	created, err := platformevents.New(uuid.New(), "tenant.created", 1, newTenant, time.Now().UTC(), "", map[string]any{
		"tenant_id": newTenant, "environment": "live", "type": "direct", "display_name": "New Ltd", "country_code": "KE",
		"region": "ke", "tier": "sandbox", "created_by": uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(created)
	if err := e.bus.Publish(ctx, "accounts.tenant.created", payload); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		var name string
		err := e.super.QueryRow(ctx, `SELECT billing_name FROM billing_profiles WHERE tenant_id = $1`, newTenant).Scan(&name)
		if err == nil && name == "New Ltd" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no profile from tenant.created on the bus: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Applications' stream, created after billing started: an activation
	// on it adds the asset to the register.
	if err := e.bus.EnsureStream(ctx, "APPLICATIONS_EVENTS", []string{"applications.>"}); err != nil {
		t.Fatal(err)
	}
	source := uuid.New()
	activation, err := platformevents.New(uuid.New(), "billable_asset.activated", 1, newTenant, time.Now().UTC(), "", map[string]any{
		"tenant_id": newTenant, "asset_type": "application", "source_id": source, "kind": "shortcode", "label": "22384",
		"country_code": "KE", "operator_code": nil, "revenue_code": "shortcode", "currency": "KES", "fee_minor": 2000000,
		"prices_include_tax": true, "interval": "month", "billing_starts_on": "2026-12-10"})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ = json.Marshal(activation)
	if err := e.bus.Publish(ctx, "applications.billable_asset.activated", payload); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		var n int
		if err := e.super.QueryRow(ctx, `SELECT count(*) FROM billable_assets WHERE source_id = $1`, source).Scan(&n); err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no asset from billable_asset.activated on the bus")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The ledger's stream, created after billing started: a live
	// usage.posted is accrued in its month (task 9.5).
	if err := e.bus.EnsureStream(ctx, "LEDGER_EVENTS", []string{"ledger.>"}); err != nil {
		t.Fatal(err)
	}
	usage, err := platformevents.New(uuid.New(), "usage.posted", 1, newTenant, time.Now().UTC(), "", map[string]any{
		"tenant_id": newTenant, "environment": "live", "account_id": uuid.New(), "batch_id": uuid.New(), "transaction_id": uuid.New(),
		"service_code": "sms", "currency": "KES", "window_start": "2026-12-10T08:00:00Z", "window_end": "2026-12-10T08:05:00Z",
		"events": 380, "tokens": "380", "value_minor": 30400, "revenue_minor": 26207, "vat_minor": 4193, "vat_inclusive": true,
		"vat_from_main_minor": 0, "vat_to_receivable_minor": 0, "holds": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ = json.Marshal(usage)
	if err := e.bus.Publish(ctx, "ledger.usage.posted", payload); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		var net int64
		if err := e.super.QueryRow(ctx, `SELECT net_minor FROM usage_accruals WHERE tenant_id = $1 AND period_month = '2026-12-01'`,
			newTenant).Scan(&net); err == nil && net == 26207 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no accrual from usage.posted on the bus")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Billing's gRPC API answers payments' page (task 9.7-2).
	conn, err := gogrpc.NewClient(cfg.GRPCAddr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	resolved, err := billingv1.NewBillingServiceClient(conn).ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: strings.Repeat("A", 43)})
	if err != nil || resolved.GetState() != billingv1.PayLinkState_PAY_LINK_STATE_UNKNOWN {
		t.Fatalf("ResolvePayLink over Run's gRPC: %v, %v", resolved, err)
	}

	// Payments' stream, created after billing started: a Pay now payment
	// is recorded against its invoice.
	if err := e.bus.EnsureStream(ctx, "PAYMENTS_EVENTS", []string{"payments.>"}); err != nil {
		t.Fatal(err)
	}
	var unpaid uuid.UUID
	if err := e.super.QueryRow(ctx, `SELECT id FROM invoices WHERE tenant_id = $1 AND status = 'paid'`, tenant).Scan(&unpaid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.super.Exec(ctx, `UPDATE invoices SET status = 'issued', paid_minor = 0, paid_at = NULL WHERE id = $1`, unpaid); err != nil {
		t.Fatal(err)
	}
	var total int64
	_ = e.super.QueryRow(ctx, `SELECT total_minor FROM invoices WHERE id = $1`, unpaid).Scan(&total)
	posted, err := platformevents.New(uuid.New(), "invoice_payment.posted", 1, tenant, time.Now().UTC(), "", map[string]any{
		"tenant_id": tenant, "intent_id": uuid.New(), "invoice_id": unpaid, "amount_minor": total, "currency": "KES",
		"credits": "receivable", "ledger_transaction_id": uuid.New(), "receipt": "SKL0000001", "paid_at": time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ = json.Marshal(posted)
	if err := e.bus.Publish(ctx, "payments.invoice_payment.posted", payload); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		var n int
		if err := e.super.QueryRow(ctx, `SELECT count(*) FROM invoice_payments WHERE invoice_id = $1 AND source = 'pay_now'`,
			unpaid).Scan(&n); err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no payment from invoice_payment.posted on the bus")
		}
		time.Sleep(100 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// TestService_RefusesBadSettings: a run time that isn't HH:MM and no
// packs stop Run before it serves.
func TestService_RefusesBadSettings(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		cfg   billing.Config
		packs map[string]*packs.Pack
		want  string
	}{
		"a run time of 25:00": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", RunAt: "25:00"},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_RUN_AT"},
		"no packs": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test"}, nil, "no packs"},
		"a plain-http pay URL": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "http://pay.example.test"},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_PAY_BASE_URL"},
		"no pay URL": {billing.Config{HTTPAddr: freeAddr(t)}, map[string]*packs.Pack{"KE": e.ke}, "BILLING_PAY_BASE_URL"},
		"a plain-http dashboard URL": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "http://dashboard.example.test"},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_DASHBOARD_URL"},
		"no SMTP for reminders": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test"},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_SMTP_ADDR"},
		"an SMTP login with no TLS": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", SMTPUsername: "u", SMTPPassword: "p"}, map[string]*packs.Pack{"KE": e.ke}, "BILLING_SMTP_*"},
		"eTIMS with no key": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", ETIMSBaseURL: "https://etims.example.test"}, map[string]*packs.Pack{"KE": e.ke}, "BILLING_ETIMS_KMS_KEY"},
		"eTIMS at a URL that isn't one": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", ETIMSBaseURL: "etims.example.test", ETIMSKMSKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_ETIMS_BASE_URL"},
		"delivery with no key": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", GotenbergURL: "http://gotenberg.example.test", ObjectStorageEndpoint: "127.0.0.1:1"},
			map[string]*packs.Pack{"KE": e.ke}, "BILLING_DOCUMENTS_KMS_KEY"},
		"delivery at a URL that isn't one": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", GotenbergURL: "gotenberg", DocumentsKMSKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)),
			ObjectStorageEndpoint: "127.0.0.1:1"}, map[string]*packs.Pack{"KE": e.ke}, "BILLING_GOTENBERG_URL"},
		"delivery with no storage": {billing.Config{HTTPAddr: freeAddr(t), PayBaseURL: "https://pay.example.test", DashboardURL: "https://dashboard.example.test", SMTPAddr: "127.0.0.1:1",
			EmailFrom: "b@example.test", GotenbergURL: "http://gotenberg.example.test",
			DocumentsKMSKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))}, map[string]*packs.Pack{"KE": e.ke},
			"BILLING_OBJECT_STORAGE_ENDPOINT"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := billing.New(c.cfg, e.pool, e.bus, billing.Clients{Accounts: billingdeps.NewAccounts(),
				Identity: billingdeps.NewIdentity(), Ledger: billingdeps.NewLedger()}, c.packs).Run(ctx)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Run: %v, want an error naming %s", err, c.want)
			}
		})
	}
}

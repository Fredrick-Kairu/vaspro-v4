//go:build integration

package applications_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/applicationsdeps"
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
	bus     *bus.Bus
	natsURL string
}

func newEnv(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../migrations/applications"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE applications_app LOGIN PASSWORD 'applications_app'; GRANT applications_service TO applications_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("applications_app", "applications_app")+"&search_path=applications,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	natsURL := testkit.StartNATSURL(t)
	b, err := bus.Connect(ctx, natsURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return env{pool: pool, bus: b, natsURL: natsURL}
}

// TestService_RunsAndPublishes: Run as production wires it serves
// /readyz and the API, and a submission's application.status_changed
// reaches APPLICATIONS_EVENTS on NATS.
func TestService_RunsAndPublishes(t *testing.T) {
	e := newEnv(t)
	accounts := applicationsdeps.NewAccounts()
	tenant, user := uuid.New(), uuid.New()
	accounts.SetTenant(tenant, adapters.Tenant{CountryCode: "KE", Currency: "KES", Status: "active", Tier: "business"})
	accounts.AddMember(tenant, user, "applications:read", "applications:manage")
	cert := accounts.AddDocument(tenant, "incorporation_cert", "accepted")
	letter := accounts.AddDocument(tenant, "authorisation_letter", "accepted")
	addr := freeAddr(t)
	svc, err := applications.New(applications.Config{HTTPAddr: addr, PacksDir: "../../packs", DashboardURL: "https://dashboard.example.com", NotifyInterval: 100 * time.Millisecond, RenewalInterval: 100 * time.Millisecond, SLAInterval: time.Hour,
		SandboxInterval: 100 * time.Millisecond, SandboxDelay: 200 * time.Millisecond, PaymentInterval: time.Hour}, e.pool, e.bus,
		applications.Clients{Accounts: accounts, Identity: applicationsdeps.NewIdentity(), Billing: applicationsdeps.NewBilling(), Mailer: applicationsdeps.NewMailer()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	base := "http://" + addr
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("/readyz never answered 200")
		}
		time.Sleep(50 * time.Millisecond)
	}

	call := func(method, path, key string, body any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Vaspro-User-Id", user.String())
		req.Header.Set("Idempotency-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %v", method, path, resp.StatusCode, out)
		}
		return out
	}
	path := "/v1/applications/tenants/" + tenant.String() + "/applications"
	draft := call(http.MethodPost, path, "create", map[string]any{"kind": "sender_id", "networks": []string{"SAFARICOM"},
		"name": "ACME", "purpose": "Order alerts", "document_ids": []string{cert.String(), letter.String()}})
	call(http.MethodPost, path+"/"+draft["id"].(string)+"/submission", "submit", nil)

	nc, err := nats.Connect(e.natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateOrUpdateConsumer(context.Background(), "APPLICATIONS_EVENTS", jetstream.ConsumerConfig{
		FilterSubject: "applications.application.status_changed", DeliverPolicy: jetstream.DeliverAllPolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	for m := range msgs.Messages() {
		var e struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(m.Data(), &e); err != nil {
			t.Fatal(err)
		}
		got = append(got, e.Data)
	}
	if len(got) != 1 || got[0]["to_state"] != "submitted" || got[0]["network"] != "SAFARICOM" {
		t.Fatalf("on NATS: %v", got)
	}

	// Run's sandbox loop takes a sandbox application's steps on its own.
	asClient := func(method, path, key string, body any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Vaspro-Client-Id", uuid.NewString())
		req.Header.Set("X-Vaspro-Tenant-Id", tenant.String())
		req.Header.Set("X-Vaspro-Environment", "sandbox")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %v", method, path, resp.StatusCode, out)
		}
		return out
	}
	sb := asClient(http.MethodPost, path, "sandbox-create", map[string]any{"kind": "shortcode", "networks": []string{"SAFARICOM"}, "purpose": "Testing"})
	asClient(http.MethodPost, path+"/"+sb["id"].(string)+"/submission", "sandbox-submit", nil)
	deadline = time.Now().Add(20 * time.Second)
	for {
		got := asClient(http.MethodGet, path+"/"+sb["id"].(string), "", nil)
		if got["items"].([]any)[0].(map[string]any)["state"] == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sandbox never reached active: %v", got["items"])
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestService_RefusesBadSettings: no packs, and a pack naming a network
// routing doesn't know, each stop New.
func TestService_RefusesBadSettings(t *testing.T) {
	e := newEnv(t)
	c := applications.Clients{Accounts: applicationsdeps.NewAccounts(), Identity: applicationsdeps.NewIdentity(), Billing: applicationsdeps.NewBilling(), Mailer: applicationsdeps.NewMailer()}
	good := applications.Config{HTTPAddr: freeAddr(t), PacksDir: "../../packs", DashboardURL: "https://dashboard.example.com", NotifyInterval: time.Second, RenewalInterval: time.Second, SLAInterval: time.Minute, SandboxInterval: time.Second,
		SandboxDelay: time.Second, PaymentInterval: time.Second}
	noPacks := good
	noPacks.PacksDir = t.TempDir()
	if _, err := applications.New(noPacks, e.pool, e.bus, c); err == nil {
		t.Error("no packs: started")
	}
	for name, change := range map[string]func(*applications.Config){
		"no SLA interval":                   func(c *applications.Config) { c.SLAInterval = 0 },
		"no sandbox interval":               func(c *applications.Config) { c.SandboxInterval = 0 },
		"no sandbox delay":                  func(c *applications.Config) { c.SandboxDelay = 0 },
		"no payment interval":               func(c *applications.Config) { c.PaymentInterval = 0 },
		"no notify interval":                func(c *applications.Config) { c.NotifyInterval = 0 },
		"no dashboard URL":                  func(c *applications.Config) { c.DashboardURL = "" },
		"a dashboard URL that isn't one":    func(c *applications.Config) { c.DashboardURL = "dashboard.example.com" },
		"a dashboard URL ending in a slash": func(c *applications.Config) { c.DashboardURL = "https://dashboard.example.com/" },
	} {
		bad := good
		change(&bad)
		if _, err := applications.New(bad, e.pool, e.bus, c); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	dir := t.TempDir()
	schema, err := os.ReadFile("../../packs/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	ke, err := os.ReadFile("../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(ke), "networks: [SAFARICOM, AIRTEL_KE, TELKOM_KE, EQUITEL]", "networks: [SAFARICOM, VODACOM_KE]", 1)
	if bad == string(ke) {
		t.Fatal("KE's sender ID networks have changed; update this test")
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), schema, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "ke"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ke", "pack.yaml"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	badNet := good
	badNet.PacksDir = dir
	_, err = applications.New(badNet, e.pool, e.bus, c)
	if err == nil || !strings.Contains(err.Error(), "VODACOM_KE") {
		t.Errorf("a network routing doesn't know: %v", err)
	}
}

// TestService_PaymentThroughBilling: Run's payment loop invoices a live
// shortcode staff approved, and an invoice.paid on billing's stream
// (created after Run started) activates it, announcing the billable asset
// on APPLICATIONS_EVENTS.
func TestService_PaymentThroughBilling(t *testing.T) {
	e := newEnv(t)
	accounts, identity, billing, mailer := applicationsdeps.NewAccounts(), applicationsdeps.NewIdentity(), applicationsdeps.NewBilling(), applicationsdeps.NewMailer()
	tenant, user, staff, session := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	identity.AddUser(user, "manager@example.com", "Ada Manager")
	accounts.SetTenant(tenant, adapters.Tenant{CountryCode: "KE", Currency: "KES", Status: "active", Tier: "business"})
	accounts.AddMember(tenant, user, "applications:read", "applications:manage")
	cert := accounts.AddDocument(tenant, "incorporation_cert", "accepted")
	identity.AddStaff(staff)
	identity.StepUp(staff, session)
	addr := freeAddr(t)
	svc, err := applications.New(applications.Config{HTTPAddr: addr, PacksDir: "../../packs", DashboardURL: "https://dashboard.example.com", NotifyInterval: 100 * time.Millisecond, RenewalInterval: 100 * time.Millisecond, SLAInterval: time.Hour,
		SandboxInterval: time.Hour, SandboxDelay: time.Hour, PaymentInterval: 100 * time.Millisecond, StreamRetry: 100 * time.Millisecond},
		e.pool, e.bus, applications.Clients{Accounts: accounts, Identity: identity, Billing: billing, Mailer: mailer})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	base := "http://" + addr
	waitFor(t, "/readyz", func() bool {
		resp, err := http.Get(base + "/readyz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == 200
	})
	call := func(as uuid.UUID, method, path string, body any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Vaspro-User-Id", as.String())
		req.Header.Set("X-Vaspro-Session-Id", session.String())
		req.Header.Set("Idempotency-Key", uuid.NewString())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %v", method, path, resp.StatusCode, out)
		}
		return out
	}
	client := "/v1/applications/tenants/" + tenant.String() + "/applications"
	x := call(user, http.MethodPost, client, map[string]any{"kind": "shortcode", "networks": []string{"SAFARICOM"},
		"purpose": "Meter readings", "document_ids": []string{cert.String()}})
	id := x["id"].(string)
	call(user, http.MethodPost, client+"/"+id+"/submission", nil)
	staffPath := "/v1/applications/staff/applications/" + id + "/networks/SAFARICOM"
	call(staff, http.MethodPost, staffPath+"/sourcing", nil)
	tk := call(staff, http.MethodPost, staffPath+"/options", map[string]any{"options": []any{map[string]any{"code": "29001",
		"setup_fee_minor": 500000, "recurring_fee_minor": 100000, "interval": "month", "prices_include_tax": true}}})
	opt := tk["application"].(map[string]any)["items"].([]any)[0].(map[string]any)["options"].([]any)[0].(map[string]any)["id"]
	got := call(user, http.MethodPost, client+"/"+id+"/networks/SAFARICOM/choice", map[string]any{"option_id": opt})
	call(staff, http.MethodPut, "/v1/applications/staff/applications/"+id+"/checklist/incorporation_cert", map[string]any{"verified": true})
	call(staff, http.MethodPost, staffPath+"/approval", nil)
	itemID := strings.TrimPrefix(got["items"].([]any)[0].(map[string]any)["id"].(string), "apn_")
	key := "application_item:" + itemID

	var invoice uuid.UUID
	waitFor(t, "the payment loop's invoice", func() bool {
		var ok bool
		invoice, _, ok = billing.Invoice(key)
		return ok
	})
	if err := e.bus.EnsureStream(context.Background(), "BILLING_EVENTS", []string{"billing.>"}); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"id": uuid.New(), "type": "invoice.paid", "version": 1, "tenant_id": tenant,
		"occurred_at": time.Now().UTC(), "data": map[string]any{"tenant_id": tenant, "invoice_id": invoice,
			"total_minor": 500000, "paid_minor": 500000, "credited_minor": 0}})
	if err := e.bus.Publish(context.Background(), "billing.invoice.paid", data); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool {
		req, _ := http.NewRequest(http.MethodGet, base+client+"/"+id, nil)
		req.Header.Set("X-Vaspro-User-Id", user.String())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		items, _ := out["items"].([]any)
		return len(items) == 1 && items[0].(map[string]any)["state"] == "active"
	})

	// Run's notification loop emails the offer, the approval and the
	// activation (task 10.6).
	waitFor(t, "the activation's email", func() bool {
		for _, m := range mailer.Sent() {
			if m.ToState == "active" && m.To == "manager@example.com" {
				return true
			}
		}
		return false
	})
	if n := len(mailer.Sent()); n != 3 {
		t.Fatalf("%d emails, want 3", n)
	}

	// Run's renewal loop expires a network whose operator expiry date is
	// today (task 10.7a), and its release reaches NATS below.
	today := time.Now().In(time.FixedZone("EAT", 3*3600)).Format(time.DateOnly)
	call(staff, http.MethodPut, staffPath+"/operator-expiry", map[string]any{"expires_on": today})
	waitFor(t, "expired by the renewal loop", func() bool {
		req, _ := http.NewRequest(http.MethodGet, base+client+"/"+id, nil)
		req.Header.Set("X-Vaspro-User-Id", user.String())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		items, _ := out["items"].([]any)
		return len(items) == 1 && items[0].(map[string]any)["state"] == "expired"
	})

	nc, err := nats.Connect(e.natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateOrUpdateConsumer(context.Background(), "APPLICATIONS_EVENTS", jetstream.ConsumerConfig{
		FilterSubject: "applications.billable_asset.activated", DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := cons.Fetch(1, jetstream.FetchMaxWait(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for m := range msgs.Messages() {
		if !strings.Contains(string(m.Data()), itemID) {
			t.Fatalf("on NATS: %s", m.Data())
		}
		n++
	}
	if n != 1 {
		t.Fatalf("%d billable_asset.activated on NATS", n)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

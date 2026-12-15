//go:build integration

package webhooks_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/staffcheck"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/tenantperms"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/api"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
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

func key(b byte) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(b), 32)))
}

// config is the environment's defaults, with test keys.
func config() webhooks.Config {
	return webhooks.Config{
		SecretsKMSKey: key(1), SecretFingerprintKey: key(2), MaxEndpoints: 16,
		RetrySchedule: "30s,2m,10m,30m,1h,3h,6h,12h,24h,24h", RetryJitter: 0.1, DisableAfter: 72 * time.Hour,
		Workers: 16, PerEndpoint: 4, BatchSize: 100, Lease: 5 * time.Minute,
		PollInterval: time.Second, RequestTimeout: 10 * time.Second, StreamRetry: 5 * time.Second,
		PacksDir: "../../packs", SinkBatch: 1000, SinkWait: time.Second,
		AttemptBodyRetention: 720 * time.Hour, DeliveryRetention: 2160 * time.Hour, RetentionInterval: time.Hour,
	}
}

// TestService_DeliversABusEventEndToEnd runs the service as production
// wires it (as a role granted webhooks_service): /readyz; an endpoint
// registered and verified through its own wiring (KMS, fingerprint key,
// Sender); then a wallet.credited published on the ledger's stream,
// which is created only after the service started, as when the ledger
// starts later, reaches the endpoint signed, through the consumer and
// the worker loop. It shuts down cleanly.
func TestService_DeliversABusEventEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../migrations/webhooks"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE webhooks_app LOGIN PASSWORD 'webhooks_app'; GRANT webhooks_service TO webhooks_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("webhooks_app", "webhooks_app")+"&search_path=webhooks,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	b, err := bus.Connect(ctx, testkit.StartNATSURL(t))
	if err != nil {
		t.Fatal(err)
	}

	accounts, identity := tenantperms.New(), staffcheck.New()
	cfg := config()
	cfg.HTTPAddr, cfg.AllowInsecureURLs = freeAddr(t), true
	cfg.PollInterval, cfg.StreamRetry, cfg.SinkWait = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	chDSN := testkit.StartClickHouse(t, testkit.WithClickHouseMigrations("../../migrations/clickhouse"))
	ch, err := adapters.OpenClickHouse(chDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	svc, err := webhooks.New(cfg, pool, b, webhooks.Clients{Accounts: accounts, Identity: identity, Events: ch})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + cfg.HTTPAddr + "/readyz") //nolint:gosec,noctx // the test's own server
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("/readyz never became ready: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	var (
		mu       sync.Mutex
		received []*http.Request
		bodies   [][]byte
	)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct {
			Data struct {
				Challenge string `json:"challenge"`
			} `json:"data"`
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received, bodies = append(received, r), append(bodies, body)
		mu.Unlock()
		_ = json.Unmarshal(body, &env)
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": env.Data.Challenge})
	}))
	defer endpoint.Close()
	user, session, tenant := uuid.New(), uuid.New(), uuid.New()
	accounts.Grant(user, tenant, app.PermCredentialsManage)
	identity.StepUp(user, session)
	// Over the HTTP API, as the gateway forwards it.
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, method, "http://"+cfg.HTTPAddr+"/v1/webhooks/tenants/"+tenant.String()+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", uuid.NewString())
		req.Header.Set(api.HeaderUserID, user.String())
		req.Header.Set(api.HeaderSessionID, session.String())
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own server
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
	created := call(http.MethodPost, "/endpoints", map[string]any{"url": endpoint.URL, "events": []string{"*"}})
	secret, _ := created["secret"].(string)
	if got := call(http.MethodPost, "/endpoints/"+created["id"].(string)+"/verification", nil); got["status"] != "active" {
		t.Fatalf("verify: %v", got)
	}

	if err := b.EnsureStream(ctx, "LEDGER_EVENTS", []string{"ledger.>"}); err != nil {
		t.Fatal(err)
	}
	env, err := events.New(uuid.New(), "wallet.credited", 1, tenant, time.Now().UTC(), "trace", map[string]any{"tenant_id": tenant, "environment": "live", "amount_minor": 500})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env)
	if err := b.Publish(ctx, "ledger.wallet.credited", raw); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	var got *http.Request
	var gotBody []byte
	for got == nil {
		mu.Lock()
		for i, r := range received {
			if r.Header.Get(domain.HeaderID) == env.ID.String() {
				got, gotBody = r, bodies[i]
			}
		}
		mu.Unlock()
		if got == nil && time.Now().After(deadline) {
			t.Fatal("the event never reached the endpoint")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := domain.Verify(secret, got.Header.Get(domain.HeaderTimestamp), got.Header.Get(domain.HeaderSignature), gotBody, time.Now()); err != nil {
		t.Fatalf("the delivery doesn't verify: %v", err)
	}
	if !strings.Contains(string(gotBody), `"amount_minor":500`) || strings.Contains(string(gotBody), "trace") {
		t.Fatalf("body %s", gotBody)
	}

	// The same event, published again, is in ClickHouse once (task 5.6).
	if err := b.Publish(ctx, "ledger.wallet.credited", raw); err != nil {
		t.Fatal(err)
	}
	raw2, err := sql.Open("clickhouse", chDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw2.Close() }()
	stored := func() (copies, distinct int64) {
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events WHERE id = ?", env.ID).Scan(&copies)
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ?", env.ID).Scan(&distinct)
		return copies, distinct
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		copies, distinct := stored()
		if copies >= 2 {
			if distinct != 1 {
				t.Fatalf("%d copies read as %d events with FINAL, want 1", copies, distinct)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sink stored %d copies of the event published twice", copies)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var source, tenantID string
	if err := raw2.QueryRowContext(ctx, "SELECT source, toString(tenant_id) FROM events FINAL WHERE id = ?", env.ID).Scan(&source, &tenantID); err != nil ||
		source != "ledger" || tenantID != tenant.String() {
		t.Fatalf("stored source %q, tenant %q (%v)", source, tenantID, err)
	}

	// Contacts' events reach the endpoint and ClickHouse too (task 6.4:
	// 6.2 added contact_import.finished without the stream).
	if err := b.EnsureStream(ctx, "CONTACTS_EVENTS", []string{"contacts.>"}); err != nil {
		t.Fatal(err)
	}
	imported, err := events.New(uuid.New(), "contact_import.finished", 1, tenant, time.Now().UTC(), "trace", map[string]any{"tenant_id": tenant, "environment": "live", "status": "completed"})
	if err != nil {
		t.Fatal(err)
	}
	rawImported, _ := json.Marshal(imported)
	if err := b.Publish(ctx, "contacts.contact_import.finished", rawImported); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for delivered := false; !delivered; {
		mu.Lock()
		for _, r := range received {
			delivered = delivered || r.Header.Get(domain.HeaderID) == imported.ID.String()
		}
		mu.Unlock()
		var n int64
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ? AND source = 'contacts'", imported.ID).Scan(&n)
		delivered = delivered && n == 1
		if !delivered && time.Now().After(deadline) {
			t.Fatal("contact_import.finished didn't reach both the endpoint and ClickHouse")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// And messaging's (task 7.12: its events need its stream consumed).
	if err := b.EnsureStream(ctx, "MESSAGING_EVENTS", []string{"messaging.>"}); err != nil {
		t.Fatal(err)
	}
	delivered, err := events.New(uuid.New(), "message.delivered", 1, tenant, time.Now().UTC(), "trace", map[string]any{
		"tenant_id": tenant, "environment": "live", "message_id": "msg_" + uuid.NewString(), "status": "delivered", "sender_id": "VASPRO",
		"segments": 1, "tokens": "1", "billable": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawDelivered, _ := json.Marshal(delivered)
	if err := b.Publish(ctx, "messaging.message.delivered", rawDelivered); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for arrived := false; !arrived; {
		mu.Lock()
		for _, r := range received {
			arrived = arrived || r.Header.Get(domain.HeaderID) == delivered.ID.String()
		}
		mu.Unlock()
		var n int64
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ? AND source = 'messaging'", delivered.ID).Scan(&n)
		arrived = arrived && n == 1
		if !arrived && time.Now().After(deadline) {
			t.Fatal("message.delivered didn't reach both the endpoint and ClickHouse")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Applications' and billing's client events reach the endpoint and
	// ClickHouse (task 10.6); their dead letters, copies of other
	// streams' events, reach neither.
	for _, s := range []struct{ stream, subjects string }{{"APPLICATIONS_EVENTS", "applications.>"}, {"BILLING_EVENTS", "billing.>"}, {"USSD_EVENTS", "ussd.>"}} {
		if err := b.EnsureStream(ctx, s.stream, []string{s.subjects}); err != nil {
			t.Fatal(err)
		}
	}
	var deadCopies []uuid.UUID
	for _, subject := range []string{"billing.dead_letter.usage", "applications.dead_letter.billing", "ussd.dead_letter.billing"} {
		copyOf, _ := events.New(uuid.New(), "invoice.paid", 1, tenant, time.Now().UTC(), "", map[string]any{"tenant_id": tenant, "environment": "live"})
		rawCopy, _ := json.Marshal(copyOf)
		if err := b.Publish(ctx, subject, rawCopy); err != nil {
			t.Fatal(err)
		}
		deadCopies = append(deadCopies, copyOf.ID)
	}
	for _, e := range []struct{ subject, eventType, source string }{
		{"applications.application.status_changed", "application.status_changed", "applications"},
		{"billing.invoice.paid", "invoice.paid", "billing"},
		{"billing.credit_note.issued", "credit_note.issued", "billing"},
		{"billing.asset.suspended", "asset.suspended", "billing"},
		{"ussd.ussd_code.status_changed", "ussd_code.status_changed", "ussd"}, // task 11.1
	} {
		ev, err := events.New(uuid.New(), e.eventType, 1, tenant, time.Now().UTC(), "", map[string]any{"tenant_id": tenant, "environment": "live"})
		if err != nil {
			t.Fatal(err)
		}
		rawEv, _ := json.Marshal(ev)
		if err := b.Publish(ctx, e.subject, rawEv); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(20 * time.Second)
		for arrived := false; !arrived; {
			mu.Lock()
			for _, r := range received {
				arrived = arrived || r.Header.Get(domain.HeaderID) == ev.ID.String()
			}
			mu.Unlock()
			var n int64
			_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ? AND source = ?", ev.ID, e.source).Scan(&n)
			arrived = arrived && n == 1
			if !arrived && time.Now().After(deadline) {
				t.Fatalf("%s didn't reach both the endpoint and ClickHouse", e.eventType)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	// The dead letters were published first, so they'd have arrived by now.
	mu.Lock()
	for _, r := range received {
		for _, id := range deadCopies {
			if r.Header.Get(domain.HeaderID) == id.String() {
				t.Errorf("a dead letter (%s) reached the endpoint", id)
			}
		}
	}
	mu.Unlock()
	for _, id := range deadCopies {
		var n int64
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events WHERE id = ?", id).Scan(&n)
		if n != 0 {
			t.Errorf("a dead letter (%s) reached ClickHouse", id)
		}
	}

	// USSD's session events reach ClickHouse for the analytics, never an
	// endpoint: they're internal (task 11.1).
	ended, err := events.New(uuid.New(), "ussd_session.ended", 1, tenant, time.Now().UTC(), "", map[string]any{"tenant_id": tenant, "environment": "live"})
	if err != nil {
		t.Fatal(err)
	}
	rawEnded, _ := json.Marshal(ended)
	if err := b.Publish(ctx, "ussd.ussd_session.ended", rawEnded); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		var n int64
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ? AND source = 'ussd'", ended.ID).Scan(&n)
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ussd_session.ended didn't reach ClickHouse")
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	for _, r := range received {
		if r.Header.Get(domain.HeaderID) == ended.ID.String() {
			t.Error("ussd_session.ended, an internal event, reached the endpoint")
		}
	}
	mu.Unlock()

	// The gateway's calls to deprecated operations reach ClickHouse too
	// (ADR 0015, task 8.1), never an endpoint.
	if err := b.EnsureStream(ctx, "GATEWAY_EVENTS", []string{"gateway.>"}); err != nil {
		t.Fatal(err)
	}
	depCall, err := events.New(uuid.New(), "api.deprecated_call", 1, tenant, time.Now().UTC(), "", map[string]any{
		"operation_id": "getOldThing", "method": "GET", "route": "/v1/x", "environment": "live",
		"deprecated_at": "2027-01-04", "sunset_at": "2027-07-05", "called_at": time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rawDep, _ := json.Marshal(depCall)
	if err := b.Publish(ctx, "gateway.api.deprecated_call", rawDep); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		var n int64
		_ = raw2.QueryRowContext(ctx, "SELECT count() FROM events FINAL WHERE id = ? AND source = 'gateway'", depCall.ID).Scan(&n)
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("api.deprecated_call didn't reach ClickHouse")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A client event that doesn't say its environment is dead-lettered on
	// its first delivery, never sent (task 8.2d).
	var dead atomic.Int32
	noEnv, _ := events.New(uuid.New(), "message.delivered", 1, tenant, time.Now().UTC(), "trace", map[string]any{"tenant_id": tenant, "status": "delivered"})
	rawNoEnv, _ := json.Marshal(noEnv)
	watch, err := b.Consume(ctx, bus.ConsumeConfig{Stream: "WEBHOOKS_EVENTS", Durable: "dlq-watch", FilterSubject: "webhooks.dead_letter.fanout", AckWait: time.Second, MaxDeliver: 1},
		func(_ context.Context, data []byte) error {
			if bytes.Equal(data, rawNoEnv) {
				dead.Add(1)
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Stop()
	if err := b.Publish(ctx, "messaging.message.delivered", rawNoEnv); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for dead.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the event without an environment wasn't dead-lettered")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Dead-lettered at once, not after the fan-out's 10 attempts.
	if err := webhooks.HandleEvent(svc, ctx, rawNoEnv); !errors.Is(err, bus.ErrDeadLetter) {
		t.Fatalf("the handler answered %v, want bus.ErrDeadLetter", err)
	}
	mu.Lock()
	for _, r := range received {
		if r.Header.Get(domain.HeaderID) == noEnv.ID.String() {
			t.Error("the event without an environment reached the endpoint")
		}
	}
	mu.Unlock()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run didn't stop")
	}
}

func TestService_RefusesBadConfig(t *testing.T) {
	good := config()
	for name, mutate := range map[string]func(*webhooks.Config){
		"a KMS key that isn't base64":       func(c *webhooks.Config) { c.SecretsKMSKey = "not base64!" },
		"a KMS key of the wrong length":     func(c *webhooks.Config) { c.SecretsKMSKey = base64.StdEncoding.EncodeToString([]byte("short")) },
		"a short fingerprint key":           func(c *webhooks.Config) { c.SecretFingerprintKey = base64.StdEncoding.EncodeToString([]byte("short")) },
		"no endpoints allowed":              func(c *webhooks.Config) { c.MaxEndpoints = 0 },
		"a malformed retry schedule":        func(c *webhooks.Config) { c.RetrySchedule = "30s,soon" },
		"jitter of 1":                       func(c *webhooks.Config) { c.RetryJitter = 1 },
		"negative jitter":                   func(c *webhooks.Config) { c.RetryJitter = -0.1 },
		"no workers":                        func(c *webhooks.Config) { c.Workers = 0 },
		"more per endpoint than workers":    func(c *webhooks.Config) { c.PerEndpoint = 32 },
		"a lease shorter than a batch":      func(c *webhooks.Config) { c.Lease = time.Minute },
		"no request timeout":                func(c *webhooks.Config) { c.RequestTimeout = 0 },
		"no disabling time":                 func(c *webhooks.Config) { c.DisableAfter = 0 },
		"no sink batch":                     func(c *webhooks.Config) { c.SinkBatch = 0 },
		"no attempt retention":              func(c *webhooks.Config) { c.AttemptBodyRetention = 0 },
		"no sweep interval":                 func(c *webhooks.Config) { c.RetentionInterval = 0 },
		"deliveries kept less than answers": func(c *webhooks.Config) { c.DeliveryRetention = 24 * time.Hour },
		"no packs":                          func(c *webhooks.Config) { c.PacksDir = "../../packs-missing/schema" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			if _, err := webhooks.New(cfg, nil, nil, webhooks.Clients{}); err == nil {
				t.Fatal("New accepted it")
			}
		})
	}
	if _, err := webhooks.New(good, nil, nil, webhooks.Clients{}); err != nil {
		t.Fatalf("the good config: %v", err)
	}
}

//go:build integration

package messaging_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/messagingdeps"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/smsengine"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/staffcheck"
)

// accountsFake is both of messaging's accounts interfaces.
type accountsFake struct {
	*messagingdeps.Accounts
	*messagingdeps.Access
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// TestService_RunsAndSends: Run as production wires it serves /readyz
// and a send over HTTP, and shuts down cleanly; bad settings are refused.
func TestService_RunsAndSends(t *testing.T) {
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../migrations/messaging"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE messaging_app LOGIN PASSWORD 'messaging_app'; GRANT messaging_service TO messaging_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("messaging_app", "messaging_app")+"&search_path=messaging,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	opts, err := redis.ParseURL(testkit.StartRedisURL(t))
	if err != nil {
		t.Fatal(err)
	}
	rdb := cache.New(opts)
	b, err := bus.Connect(ctx, testkit.StartNATSURL(t))
	if err != nil {
		t.Fatal(err)
	}

	tenant, sender := uuid.New(), uuid.New()
	acc, access, ledger := messagingdeps.NewAccounts(), messagingdeps.NewAccess(), messagingdeps.NewLedger()
	acc.Set(tenant, messagingdeps.Starter())
	access.Grant(sender, tenant, app.PermSend, app.PermRead, app.PermManage)
	ledger.SetRate("KE", decimal.NewFromInt(1))
	ledger.Fund(tenant, decimal.NewFromInt(10))
	contacts := messagingdeps.NewContacts()
	group := uuid.New()
	contacts.SetAudience(group, "+254700000002", "+254700000003")
	clients := messaging.Clients{Accounts: accountsFake{acc, access}, Contacts: contacts, Ledger: ledger, Identity: staffcheck.New()}
	raw := testkit.StartRabbitMQURL(t)
	conn, err := amqp.Dial(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var bases []string
	for _, q := range adapters.AllowedQueues() {
		bases = append(bases, string(q))
	}
	// The engine answers each hand-off: accepted by the SMSC, then
	// delivered, at the dlr_url v4 sent, as if from its own address.
	httpAddr := freeAddr(t)
	fake, err := smsengine.Start(conn, bases, smsengine.WithReports(
		func(smsengine.Delivery) []smsengine.Report {
			return []smsengine.Report{{Type: 8, DLRValue: "ACK/"}, {Type: 1, DLRValue: "id:A1 sub:001 dlvrd:001 stat:DELIVRD err:000 text:Karibu"}}
		},
		func(dlrURL string, query url.Values) error {
			u, err := url.Parse(dlrURL)
			if err != nil || u.Scheme != "https" || u.Host != "api.example.test" {
				return fmt.Errorf("dlr_url %q isn't v4's", dlrURL)
			}
			u.Scheme, u.Host, u.RawQuery = "http", httpAddr, query.Encode()
			req, _ := http.NewRequest(http.MethodGet, u.String(), nil)
			req.Header.Set("X-Vaspro-Client-Ip", "192.0.2.10")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("report answered %d", resp.StatusCode)
			}
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Close() })
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	proxy := testkit.NewProxy(t, u.Host)
	u.Host = proxy.Addr()

	cfg := messaging.Config{
		DatabaseURL: "unused", HTTPAddr: httpAddr, RedisURL: "unused", PacksDir: "../../packs",
		RecipientHashKey: base64.StdEncoding.EncodeToString(make([]byte, 32)),
		EngineURL:        u.String(), PublicBaseURL: "https://api.example.test/",
		DLRTokenKey: base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")), DLRSourceCIDRs: "192.0.2.0/24, 198.51.100.0/24",
		SettleInterval: time.Second,
		EngineChannels: 8, EngineBatchSize: 500, EnginePublishTimeout: 5 * time.Second, EngineRetry: 200 * time.Millisecond,
		HandOffBatch: 100, HandOffPoll: 100 * time.Millisecond,
		SandboxPoll:     100 * time.Millisecond,
		CampaignMaxPace: 600, CampaignDefaultPace: 60, CampaignRunners: 2, CampaignPoll: 100 * time.Millisecond,
		CampaignInlineWait: 2 * time.Second, ObjectStorageBucket: "messaging", MaxUploadBytes: 20 << 20, FileRetention: 48 * time.Hour,
	}

	for name, change := range map[string]func(*messaging.Config){
		"a hash key of 16 bytes":        func(c *messaging.Config) { c.RecipientHashKey = base64.StdEncoding.EncodeToString(make([]byte, 16)) },
		"a hash key that isn't base64":  func(c *messaging.Config) { c.RecipientHashKey = "!!" },
		"no packs that can send SMS":    func(c *messaging.Config) { c.PacksDir = t.TempDir() },
		"a plain-http public URL":       func(c *messaging.Config) { c.PublicBaseURL = "http://api.example.test" },
		"a DLR key of 16 bytes":         func(c *messaging.Config) { c.DLRTokenKey = base64.StdEncoding.EncodeToString(make([]byte, 16)) },
		"a source range that isn't one": func(c *messaging.Config) { c.DLRSourceCIDRs = "192.0.2.0/33" },
		"no settle interval":            func(c *messaging.Config) { c.SettleInterval = 0 },
		"no hand-off batch":             func(c *messaging.Config) { c.HandOffBatch = 0 },
		"no hand-off poll":              func(c *messaging.Config) { c.HandOffPoll = 0 },
		"no engine channels":            func(c *messaging.Config) { c.EngineChannels = 0 },
		"no campaign poll":              func(c *messaging.Config) { c.CampaignPoll = 0 },
		"no sandbox poll":               func(c *messaging.Config) { c.SandboxPoll = 0 },
		"no campaign runners":           func(c *messaging.Config) { c.CampaignRunners = 0 },
		"a default pace over the most":  func(c *messaging.Config) { c.CampaignDefaultPace = 601 },
		"storage without its keys":      func(c *messaging.Config) { c.ObjectStorageEndpoint = "127.0.0.1:9" },
		"a files key of 16 bytes": func(c *messaging.Config) {
			c.ObjectStorageEndpoint, c.ObjectStoragePublicEndpoint, c.ObjectStorageAccessKey, c.ObjectStorageSecretKey = "127.0.0.1:9", "127.0.0.1:9", "a", "b"
			c.ClamAVAddr, c.FilesKMSKey = "127.0.0.1:9", base64.StdEncoding.EncodeToString(make([]byte, 16))
		},
	} {
		bad := cfg
		change(&bad)
		if _, err := messaging.New(bad, pool, rdb, b, clients); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	svc, err := messaging.New(cfg, pool, rdb, b, clients)
	if err != nil {
		t.Fatal(err)
	}
	// The broker is down when the service starts: the API still serves.
	proxy.Cut()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- svc.Run(runCtx) }()
	base := "http://" + cfg.HTTPAddr
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("/readyz never answered: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Run made MESSAGING_EVENTS; every event the relay publishes is read.
	var (
		evMu sync.Mutex
		evs  []events.Envelope
	)
	consumer, err := b.Consume(ctx, bus.ConsumeConfig{Stream: "MESSAGING_EVENTS", Durable: "test", FilterSubject: "messaging.>", AckWait: 5 * time.Second, MaxDeliver: 1},
		func(_ context.Context, raw []byte) error {
			var env events.Envelope
			_ = json.Unmarshal(raw, &env)
			evMu.Lock()
			evs = append(evs, env)
			evMu.Unlock()
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Stop()
	eventsOf := func(id string) []string {
		evMu.Lock()
		defer evMu.Unlock()
		var out []string
		for _, e := range evs {
			var d map[string]any
			_ = json.Unmarshal(e.Data, &d)
			if d["message_id"] == id || d["campaign_id"] == id {
				out = append(out, e.Type)
			}
		}
		return out
	}

	body, _ := json.Marshal(map[string]any{"to": "0700000001", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional"})
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/messaging/tenants/"+tenant.String()+"/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "svc-1")
	req.Header.Set("X-Vaspro-User-Id", sender.String())
	req.Header.Set("X-Vaspro-Session-Id", uuid.NewString())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || !strings.HasPrefix(m["id"].(string), "msg_") || len(ledger.Holds()) != 1 {
		t.Fatalf("send: %d %v, %d holds", resp.StatusCode, m, len(ledger.Holds()))
	}
	if _, ok := ledger.Holds()[adapters.HoldRef{Type: adapters.HoldMessage, ID: uuid.MustParse(strings.TrimPrefix(m["id"].(string), "msg_"))}]; !ok {
		t.Fatal("the hold isn't the message's")
	}
	if n := len(fake.Deliveries()); n != 0 {
		t.Fatalf("%d deliveries while the broker was down", n)
	}

	// Back: Run's own loop connects and hands the message off.
	proxy.Restore()
	waitCtx, cancelWait := context.WithTimeout(ctx, 15*time.Second)
	defer cancelWait()
	d, err := fake.WaitFor(waitCtx, 1)
	if err != nil {
		t.Fatalf("the message never reached the engine: %v", err)
	}
	if !strings.Contains(string(d[0].Body), "254700000001") {
		t.Fatalf("delivered %s", d[0].Body)
	}

	// The engine's reports come back through the DLR route: delivered,
	// and the hold captured by the report or the sweep.
	ref := adapters.HoldRef{Type: adapters.HoldMessage, ID: uuid.MustParse(strings.TrimPrefix(m["id"].(string), "msg_"))}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/messaging/tenants/"+tenant.String()+"/messages/"+m["id"].(string), nil)
		req.Header.Set("X-Vaspro-User-Id", sender.String())
		req.Header.Set("X-Vaspro-Session-Id", uuid.NewString())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&got)
		_ = resp.Body.Close()
		if _, settled := ledger.SettledAs(ref); got["status"] == "delivered" && settled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not delivered and settled: %v; the engine's errors: %v", got["status"], fake.ReportErrors())
		}
	}
	if errs := fake.ReportErrors(); len(errs) != 0 {
		t.Fatalf("reports refused: %v", errs)
	}
	// Its events reach the bus through the outbox, once each, in order.
	for deadline := time.Now().Add(10 * time.Second); fmt.Sprint(eventsOf(m["id"].(string))) != "[message.accepted message.sent message.delivered]"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the message's events: %v", eventsOf(m["id"].(string)))
		}
	}

	// A campaign over HTTP, expanded by Run's runner and handed off whole
	// to VASPRO_OUTBOX_API by its hand-off loop.
	cbody, _ := json.Marshal(map[string]any{"name": "November", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional",
		"audience": map[string]any{"type": "group", "id": group.String()}})
	req, _ = http.NewRequest(http.MethodPost, base+"/v1/messaging/tenants/"+tenant.String()+"/campaigns", bytes.NewReader(cbody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "svc-campaign")
	req.Header.Set("X-Vaspro-User-Id", sender.String())
	req.Header.Set("X-Vaspro-Session-Id", uuid.NewString())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("campaign: %d", resp.StatusCode)
	}
	batchCtx, cancelBatch := context.WithTimeout(ctx, 15*time.Second)
	defer cancelBatch()
	all, err := fake.WaitFor(batchCtx, 2)
	if err != nil {
		t.Fatalf("the campaign never reached the engine: %v", err)
	}
	var batch map[string]json.RawMessage
	if all[1].Base != string(adapters.QueueOutboxAPI) || json.Unmarshal(all[1].Body, &batch) != nil || len(batch) != 3 || batch["campaignId"] == nil {
		t.Fatalf("the batch: %s %s", all[1].Base, all[1].Body)
	}
	var campaignID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM messaging.campaigns LIMIT 1`).Scan(&campaignID); err == nil {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			got := eventsOf(campaignID)
			sorted := append([]string(nil), got...)
			sort.Strings(sorted)
			if fmt.Sprint(sorted) == "[message.accepted message.accepted message.sent message.sent]" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the campaign's events: %v", got)
			}
		}
	}

	// A sandbox credential's message: Run's sandbox loop hands it to the
	// simulator, whose scripted reports deliver it; the engine never sees it.
	before := len(fake.Deliveries())
	sbody, _ := json.Marshal(map[string]any{"to": "+254700000005", "sender_id": "VASPRO", "text": "Karibu", "purpose": "transactional"})
	req, _ = http.NewRequest(http.MethodPost, base+"/v1/messaging/tenants/"+tenant.String()+"/messages", bytes.NewReader(sbody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "svc-sandbox")
	client := uuid.NewString()
	req.Header.Set("X-Vaspro-Client-Id", client)
	req.Header.Set("X-Vaspro-Tenant-Id", tenant.String())
	req.Header.Set("X-Vaspro-Environment", "sandbox")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sm map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&sm)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || sm["environment"] != "sandbox" {
		t.Fatalf("sandbox send: %d %v", resp.StatusCode, sm)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/messaging/tenants/"+tenant.String()+"/messages/"+sm["id"].(string), nil)
		req.Header.Set("X-Vaspro-Client-Id", client)
		req.Header.Set("X-Vaspro-Tenant-Id", tenant.String())
		req.Header.Set("X-Vaspro-Environment", "sandbox")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&got)
		_ = resp.Body.Close()
		if got["status"] == "delivered" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sandbox message: %v", got)
		}
	}
	if len(fake.Deliveries()) != before {
		t.Fatal("the engine got a sandbox message")
	}

	stop()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run didn't stop")
	}
}

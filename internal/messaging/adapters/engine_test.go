package adapters

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

var nairobi = mustLocation("Africa/Nairobi")

func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func correlator(t *testing.T, n int64) domain.Correlator {
	t.Helper()
	c, err := domain.NewCorrelator(n)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const testDLRURL = "https://v4.example.test/v1/messaging/dlr/engine"

// safaricom is KE's configured route (internal/routing).
var safaricom = routing.Route{V3Network: "SAFARICOM", NetworkRegex: 1, AlertType: "TRANSACTIONAL"}

func keRoutes(t *testing.T) routing.Table {
	t.Helper()
	ke, err := routing.KE()
	if err != nil {
		t.Fatal(err)
	}
	return ke
}

// testRoutes configures every KE network with made-up values, for tests
// about bodies rather than routing. Never the real table.
func testRoutes(t *testing.T) routing.Table {
	t.Helper()
	tab, err := routing.Parse([]byte(`{"networks":[
		{"network":"SAFARICOM","v3_network":"SAFARICOM","network_regex":1,"alert_type":"TRANSACTIONAL"},
		{"network":"AIRTEL_KE","v3_network":"AIRTEL_KE","network_regex":1,"alert_type":"TRANSACTIONAL"},
		{"network":"TELKOM_KE","v3_network":"TELKOM_KE","network_regex":1,"alert_type":"TRANSACTIONAL"},
		{"network":"EQUITEL","v3_network":"EQUITEL","network_regex":1,"alert_type":"TRANSACTIONAL"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func quick(t *testing.T) QuickHandOff {
	return QuickHandOff{
		Correlator: correlator(t, 100_000_000_000_042),
		CampaignID: 1000001,
		Pages:      1,
		SMSID:      "QUICKSENDVERIFICATION",
		Network:    "SAFARICOM",
		Recipient:  "+254700000001",
		SenderID:   "TESTSENDER",
		Text:       "Test message 0001 for contract samples.",
		CreatedAt:  time.Date(2026, 11, 23, 7, 15, 0, 0, time.UTC), // 10:15 in Nairobi
	}
}

// TestPHPJSON: bodies are encoded as v3's PHP json_encode with its default
// flags does (findings §2: `json_encode($payload)`): slashes and every
// non-ASCII character escaped, <, > and & left alone.
func TestPHPJSON(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"a URL's slashes", map[string]string{"a": "https://x.test/y"}, `{"a":"https:\/\/x.test\/y"}`},
		{"an accented letter", "Habari, Jos\u00e9", `"Habari, Jos\u00e9"`},
		{"an emoji as a surrogate pair", "Hi \U0001F600", `"Hi \ud83d\ude00"`},
		{"GSM-7 extended characters", "\u20ac[]{}~^|\\", `"\u20ac[]{}~^|\\"`},
		{"HTML characters unescaped", `<a href='x'>&</a>`, `"<a href='x'>&<\/a>"`},
		{"a quote", `say "hi"`, `"say \"hi\""`},
		{"control characters", "\b\f\n\r\t\x01", `"\b\f\n\r\t\u0001"`},
		{"line and paragraph separators", "\u2028\u2029", `"\u2028\u2029"`},
		{"integers", map[string]int{"n": 1}, `{"n":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := phpJSON(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("phpJSON(%q) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

// TestQuickQueueFor: v3's spread kept but made deterministic (ADR 0014,
// recommendation 2). v3 drew rand(0,5): 1, 2, 3 and 5 chose the numbered
// queue, 0 and 4 the base one. v4 uses the correlator mod 6 the same way.
func TestQuickQueueFor(t *testing.T) {
	const c0 = int64(100_000_000_000_000) // ≡ 4 (mod 6)
	cases := []struct {
		name         string
		correlator   int64
		network      string
		networkRegex int
		want         QueueName
	}{
		{"slot 4 → the base queue", c0, "SAFARICOM", 1, QueueQuick},
		{"slot 5 → _5", c0 + 1, "SAFARICOM", 1, QueueQuick5},
		{"slot 0 → the base queue", c0 + 2, "AIRTEL_KE", 1, QueueQuick},
		{"slot 1 → _1", c0 + 3, "TELKOM_KE", 1, QueueQuick1},
		{"slot 2 → _2", c0 + 4, "EQUITEL", 1, QueueQuick2},
		{"slot 3 → _3", c0 + 5, "SAFARICOM", 1, QueueQuick3},
		{"Ghana → _6", c0 + 3, "GHANA_TRX", 1, QueueQuick6},
		{"network_regex 2 → _7", c0 + 3, "UK_TRX", 2, QueueQuick7},
		{"Ghana wins over network_regex 2", c0 + 3, "GHANA_TRX", 2, QueueQuick6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := QuickQueueFor(correlator(t, tc.correlator), tc.network, tc.networkRegex); got != tc.want {
				t.Fatalf("QuickQueueFor(%d, %s, %d) = %s, want %s", tc.correlator, tc.network, tc.networkRegex, got, tc.want)
			}
		})
	}

	t.Run("the spread over 6,000 correlators", func(t *testing.T) {
		counts := map[QueueName]int{}
		for i := range int64(6000) {
			counts[QuickQueueFor(correlator(t, c0+i), "SAFARICOM", 1)]++
		}
		want := map[QueueName]int{QueueQuick: 2000, QueueQuick1: 1000, QueueQuick2: 1000, QueueQuick3: 1000, QueueQuick5: 1000}
		if len(counts) != len(want) {
			t.Fatalf("counts = %v, want %v", counts, want)
		}
		for q, n := range want {
			if counts[q] != n {
				t.Fatalf("counts = %v, want %v", counts, want)
			}
		}
	})
}

func TestQueueNames(t *testing.T) {
	q, ex, rk := QueueOutboxAPI.Queue(), QueueOutboxAPI.Exchange(), QueueOutboxAPI.RoutingKey()
	if q != "VASPRO_OUTBOX_API_QUEUE" || ex != "VASPRO_OUTBOX_API_EXCHANGE" || rk != "VASPRO_OUTBOX_API_ROUTE" {
		t.Fatalf("names = %s %s %s", q, ex, rk)
	}
	for _, name := range AllowedQueues() {
		if strings.Contains(string(name), "BULK_COMPOSE") {
			t.Fatalf("%s may be published to: v4 never uses VASPRO_BULK_COMPOSE (ADR 0014)", name)
		}
	}
	if len(AllowedQueues()) != 8 {
		t.Fatalf("AllowedQueues() = %v: the quick family (base, _1, _2, _3, _5, _6, _7) and OUTBOX_API", AllowedQueues())
	}
}

// TestQuickBody pins the exact bytes for one message (findings §3.1).
func TestQuickBody(t *testing.T) {
	h := quick(t)
	h.Text = "Habari Jos\u00e9, 50% off <today>/kesho \U0001F600"
	got, err := quickBody(h, safaricom, testDLRURL, nairobi)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"campaign_id":"1000001","message_pages":1,"sms-id":"QUICKSENDVERIFICATION","network_regex":1,` +
		`"network":"SAFARICOM","alert_type":"TRANSACTIONAL","recipients":"254700000001","outbox_id":"100000000000042",` +
		`"short_code":"TESTSENDER","gateway":1,"message":"Habari Jos\u00e9, 50% off <today>\/kesho \ud83d\ude00",` +
		`"date_created":"2026-11-23 10:15:00","dlr_url":"https:\/\/v4.example.test\/v1\/messaging\/dlr\/engine",` +
		`"auth_token":"auth_token_api"}`
	if string(got) != want {
		t.Fatalf("quickBody =\n%s\nwant\n%s", got, want)
	}
}

func batch(t *testing.T, n int) []BatchItem {
	items := make([]BatchItem, n)
	for i := range items {
		items[i] = BatchItem{
			Correlator: correlator(t, 100_000_000_000_000+int64(i)),
			Recipient:  "+2547000000" + strconv.Itoa(10+i%90),
			Network:    "SAFARICOM",
			Text:       "Test message 0001 for contract samples.",
			SenderID:   "TESTSENDER",
			SendAt:     time.Date(2026, 11, 23, 7, 15, 0, 0, time.UTC),
		}
	}
	return items
}

// TestOutboxAPIBody pins the exact bytes for a batch (findings §3.2): an
// object, campaignId first, then the items under "0", "1", ….
func TestOutboxAPIBody(t *testing.T) {
	items := batch(t, 2)
	items[1].Network = "AIRTEL_KE"
	got, err := outboxAPIBody(1000002, items, testRoutes(t), nairobi)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"campaignId":1000002,` +
		`"0":{"correlator":"100000000000000","msisdn":"254700000010","network":"SAFARICOM","message":"Test message 0001 for contract samples.","short_code":"TESTSENDER","send_time":"2026-11-23 10:15:00"},` +
		`"1":{"correlator":"100000000000001","msisdn":"254700000011","network":"AIRTEL_KE","message":"Test message 0001 for contract samples.","short_code":"TESTSENDER","send_time":"2026-11-23 10:15:00"}}`
	if string(got) != want {
		t.Fatalf("outboxAPIBody =\n%s\nwant\n%s", got, want)
	}
}

func TestQuickBody_Refusals(t *testing.T) {
	legacy, err := domain.ParseCorrelator("5470000001")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*QuickHandOff){
		"a v3 correlator":     func(h *QuickHandOff) { h.Correlator = legacy },
		"no correlator":       func(h *QuickHandOff) { h.Correlator = domain.Correlator{} },
		"a local number":      func(h *QuickHandOff) { h.Recipient = "0700000001" },
		"a number without +":  func(h *QuickHandOff) { h.Recipient = "254700000001" },
		"letters in a number": func(h *QuickHandOff) { h.Recipient = "+2547000000a1" },
		"no text":             func(h *QuickHandOff) { h.Text = "" },
		"no pages":            func(h *QuickHandOff) { h.Pages = 0 },
		"no network":          func(h *QuickHandOff) { h.Network = "" },
		"no sender ID":        func(h *QuickHandOff) { h.SenderID = "" },
		"no caller tag":       func(h *QuickHandOff) { h.SMSID = "" },
		"no creation time":    func(h *QuickHandOff) { h.CreatedAt = time.Time{} },
		"a negative campaign": func(h *QuickHandOff) { h.CampaignID = -1 },
		"invalid UTF-8":       func(h *QuickHandOff) { h.Text = "\xff" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h := quick(t)
			change(&h)
			if _, err := quickBody(h, safaricom, testDLRURL, nairobi); !errors.Is(err, ErrInvalidHandOff) {
				t.Fatalf("quickBody = %v, want ErrInvalidHandOff", err)
			}
		})
	}
}

func TestEngineConfig_Refusals(t *testing.T) {
	valid := EngineConfig{URL: "amqp://x", DLRURL: testDLRURL, TimeZone: nairobi, BatchSize: 500, Channels: 8, PublishTimeout: time.Second}
	cases := map[string]func(*EngineConfig){
		"no broker URL":           func(c *EngineConfig) { c.URL = "" },
		"no DLR URL":              func(c *EngineConfig) { c.DLRURL = "" },
		"a plain-http DLR URL":    func(c *EngineConfig) { c.DLRURL = "http://v4.example.test/dlr" },
		"a relative DLR URL":      func(c *EngineConfig) { c.DLRURL = "/v1/messaging/dlr/engine" },
		"a DLR URL with userinfo": func(c *EngineConfig) { c.DLRURL = "https://u:p@v4.example.test/dlr" },
		"a DLR URL with no host":  func(c *EngineConfig) { c.DLRURL = "https:///dlr" },
		"no time zone":            func(c *EngineConfig) { c.TimeZone = nil },
		"a batch of 0":            func(c *EngineConfig) { c.BatchSize = 0 },
		"no channels":             func(c *EngineConfig) { c.Channels = 0 },
		"no publish timeout":      func(c *EngineConfig) { c.PublishTimeout = 0 },
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("the valid config: %v", err)
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			c := valid
			change(&c)
			if err := c.Validate(); err == nil {
				t.Fatalf("%s accepted", name)
			}
		})
	}
	if d := DefaultEngineConfig(); d.BatchSize != 500 || d.Channels < 1 || d.PublishTimeout <= 0 {
		t.Fatalf("DefaultEngineConfig() = %+v: batches start at 500 (ADR 0014)", d)
	}
}

// recordingPublisher stands in for the broker in unit tests.
type recordingPublisher struct {
	failAt    int // 1-based publish that fails; 0 never
	published []published
}

type published struct {
	queue QueueName
	body  []byte
}

var errBroker = errors.New("broker said no")

func (p *recordingPublisher) publish(_ context.Context, q QueueName, body []byte) error {
	if p.failAt == len(p.published)+1 {
		return errBroker
	}
	p.published = append(p.published, published{q, body})
	return nil
}

func (p *recordingPublisher) close() error { return nil }

func newTestEngine(t *testing.T, p publisher, batchSize int) *Engine {
	return &Engine{pub: p, routes: keRoutes(t), dlrURL: testDLRURL, loc: nairobi, batchSize: batchSize}
}

// TestHandOffBatch_Chunks: a batch goes out as messages of at most
// BatchSize items, in order, each numbered from "0".
func TestHandOffBatch_Chunks(t *testing.T) {
	p := &recordingPublisher{}
	e := newTestEngine(t, p, 500)
	n, err := e.HandOffBatch(context.Background(), 7, batch(t, 1201))
	if err != nil || n != 1201 {
		t.Fatalf("HandOffBatch = %d, %v", n, err)
	}
	if len(p.published) != 3 {
		t.Fatalf("%d messages, want 3", len(p.published))
	}
	for i, size := range []int{500, 500, 201} {
		m := p.published[i]
		if m.queue != QueueOutboxAPI {
			t.Fatalf("message %d went to %s", i, m.queue)
		}
		if got := strings.Count(string(m.body), `"correlator"`); got != size {
			t.Fatalf("message %d has %d items, want %d", i, got, size)
		}
		last := `"` + strconv.Itoa(size-1) + `":{`
		if !strings.Contains(string(m.body), `"0":{`) || !strings.Contains(string(m.body), last) {
			t.Fatalf("message %d isn't numbered 0 to %d", i, size-1)
		}
	}
	first := `"correlator":"` + strconv.FormatInt(100_000_000_000_500, 10) + `"`
	if !strings.Contains(string(p.published[1].body), first) {
		t.Fatalf("the second message doesn't start at item 500")
	}
}

// TestHandOffBatch_StopsAtTheFirstFailure: the count says how many items
// went out, so the caller retries only the rest.
func TestHandOffBatch_StopsAtTheFirstFailure(t *testing.T) {
	p := &recordingPublisher{failAt: 2}
	e := newTestEngine(t, p, 500)
	n, err := e.HandOffBatch(context.Background(), 7, batch(t, 1201))
	if !errors.Is(err, errBroker) || n != 500 || len(p.published) != 1 {
		t.Fatalf("HandOffBatch = %d, %v after %d messages; want 500, the broker's error, 1", n, err, len(p.published))
	}
}

func TestHandOffBatch_Refusals(t *testing.T) {
	p := &recordingPublisher{}
	e := newTestEngine(t, p, 500)
	if _, err := e.HandOffBatch(context.Background(), 7, nil); !errors.Is(err, ErrInvalidHandOff) {
		t.Fatalf("an empty batch: %v", err)
	}
	items := batch(t, 3)
	items[2].Recipient = "0700000001"
	if n, err := e.HandOffBatch(context.Background(), 7, items); !errors.Is(err, ErrInvalidHandOff) || n != 0 {
		t.Fatalf("a bad item: %d, %v", n, err)
	}
	if _, err := e.HandOffBatch(context.Background(), -1, batch(t, 1)); !errors.Is(err, ErrInvalidHandOff) {
		t.Fatalf("a negative campaign: %v", err)
	}
	placeholder := batch(t, 3)
	placeholder[1].Network = "AIRTEL_KE"
	if n, err := e.HandOffBatch(context.Background(), 7, placeholder); !errors.Is(err, routing.ErrRouteNotConfigured) || n != 0 {
		t.Fatalf("an item on a placeholder network: %d, %v", n, err)
	}
	if len(p.published) != 0 {
		t.Fatalf("refused batches published %d messages", len(p.published))
	}
}

// TestHandOffQuick_PicksTheQueue and carries v4's DLR URL, never another.
func TestHandOffQuick_PicksTheQueue(t *testing.T) {
	p := &recordingPublisher{}
	e := newTestEngine(t, p, 500)
	h := quick(t)
	h.Correlator = correlator(t, 100_000_000_000_003) // slot 1
	q, err := e.HandOffQuick(context.Background(), h)
	if err != nil || q != QueueQuick1 || len(p.published) != 1 || p.published[0].queue != QueueQuick1 {
		t.Fatalf("HandOffQuick = %s, %v; published %v", q, err, p.published)
	}
	if !strings.Contains(string(p.published[0].body), `"dlr_url":"https:\/\/v4.example.test\/v1\/messaging\/dlr\/engine"`) {
		t.Fatalf("the body doesn't carry v4's DLR URL: %s", p.published[0].body)
	}
}

// TestAMQPPublisher_RefusesOtherQueues: only the allowed queues can be
// published to, checked before the broker is touched.
func TestAMQPPublisher_RefusesOtherQueues(t *testing.T) {
	p := &amqpPublisher{}
	for _, q := range []QueueName{"VASPRO_BULK_COMPOSE", "VASPRO_NESTED", "VASPRO_OUTBOXTEST_1", "VASPRO_DLR", "TZ_SMS", ""} {
		if err := p.publish(context.Background(), q, []byte("{}")); !errors.Is(err, ErrQueueNotAllowed) {
			t.Fatalf("publish to %q: %v, want ErrQueueNotAllowed", q, err)
		}
	}
}

// TestHandOffQuick_RefusesUnroutedNetworks: a network whose routing is a
// placeholder (Airtel, Telkom and Equitel until v3's networks table
// arrives) or absent is ROUTE_NOT_CONFIGURED, and nothing is published.
func TestHandOffQuick_RefusesUnroutedNetworks(t *testing.T) {
	p := &recordingPublisher{}
	e := newTestEngine(t, p, 500)
	for _, n := range []string{"AIRTEL_KE", "TELKOM_KE", "EQUITEL", "UNKNOWN", "GHANA_TRX", ""} {
		h := quick(t)
		h.Network = msisdn.Network(n)
		if _, err := e.HandOffQuick(context.Background(), h); !errors.Is(err, routing.ErrRouteNotConfigured) {
			t.Errorf("%q: %v, want ErrRouteNotConfigured", n, err)
		}
	}
	if len(p.published) != 0 {
		t.Fatalf("%d messages published", len(p.published))
	}
}

// TestHandOffQuick_RoutingComesFromTheTable: network_regex, gateway and
// alert_type are the table's for the network.
func TestHandOffQuick_RoutingComesFromTheTable(t *testing.T) {
	tab, err := routing.Parse([]byte(`{"networks":[{"network":"SAFARICOM","v3_network":"SAFARICOM","network_regex":2,"alert_type":"INTERNATIONAL"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := &recordingPublisher{}
	e := &Engine{pub: p, routes: tab, dlrURL: testDLRURL, loc: nairobi, batchSize: 500}
	q, err := e.HandOffQuick(context.Background(), quick(t))
	if err != nil || q != QueueQuick7 {
		t.Fatalf("HandOffQuick = %s, %v; network_regex 2 goes to _7", q, err)
	}
	body := string(p.published[0].body)
	for _, want := range []string{`"network_regex":2`, `"gateway":2`, `"alert_type":"INTERNATIONAL"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %s: %s", want, body)
		}
	}
}

// TestEngine_RefusesSandboxMessages: a sandbox message never reaches the
// engine's broker (task 7.13).
func TestEngine_RefusesSandboxMessages(t *testing.T) {
	p := &recordingPublisher{}
	e := newTestEngine(t, p, 500)
	c, _ := domain.NewCorrelator(100000000000042)
	if _, err := e.HandOffQuick(context.Background(), QuickHandOff{Correlator: c, Recipient: "+254700000001", Network: "SAFARICOM", SenderID: "VASPRO", Text: "x", Sandbox: true}); !errors.Is(err, ErrWrongEnvironment) {
		t.Errorf("quick: %v", err)
	}
	items := batch(t, 3)
	items[2].Sandbox = true
	if _, err := e.HandOffBatch(context.Background(), 1, items); !errors.Is(err, ErrWrongEnvironment) {
		t.Errorf("a batch with one sandbox item: %v", err)
	}
	if len(p.published) != 0 {
		t.Fatalf("%d published", len(p.published))
	}
}

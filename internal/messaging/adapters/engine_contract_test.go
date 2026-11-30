//go:build integration && contract_provisional

package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	v3 "github.com/Fredrick-Kairu/vaspro-v4/internal/contract/v3"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
)

// v4's hand-offs against the v3 samples in test/contract/v3 (ADR 0014),
// through a real broker. The samples are provisional (derived from the v3
// code), hence the tag; the same tests check the captures once they land.
//
// A body matches its sample field by field: the same names in the same
// order, the same JSON types, and the same values, except the correlator
// (v4's own range) and dlr_url (v4's own endpoint, never the client's).

// field is one JSON value in document order: its path, kind and, for
// scalars, its text.
type field struct {
	path, kind, value string
}

func fieldsOf(raw []byte) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out []field
	var walk func(path string) error
	walk = func(path string) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				out = append(out, field{path, "object", ""})
				for dec.More() {
					k, err := dec.Token()
					if err != nil {
						return err
					}
					if err := walk(path + "." + k.(string)); err != nil {
						return err
					}
				}
			case '[':
				out = append(out, field{path, "array", ""})
				for i := 0; dec.More(); i++ {
					if err := walk(fmt.Sprintf("%s[%d]", path, i)); err != nil {
						return err
					}
				}
			}
			_, err := dec.Token() // the closing delimiter
			return err
		case string:
			out = append(out, field{path, "string", v})
		case json.Number:
			out = append(out, field{path, "number", v.String()})
		case bool:
			out = append(out, field{path, "bool", strconv.FormatBool(v)})
		case nil:
			out = append(out, field{path, "null", ""})
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("more after the JSON value")
	}
	return out, nil
}

// matchSample compares body with the sample. own(path) says a value is
// v4's own and checks it instead.
func matchSample(t *testing.T, sample, body []byte, own map[string]func(string) error) {
	t.Helper()
	want, err := fieldsOf(sample)
	if err != nil {
		t.Fatalf("the sample: %v", err)
	}
	got, err := fieldsOf(body)
	if err != nil {
		t.Fatalf("v4's body: %v\n%s", err, body)
	}
	if len(got) != len(want) {
		t.Fatalf("v4's body has %d fields, the sample %d\nv4:     %v\nsample: %v", len(got), len(want), got, want)
	}
	for i := range want {
		w, g := want[i], got[i]
		if g.path != w.path || g.kind != w.kind {
			t.Errorf("field %d: v4 has %s (%s), the sample %s (%s)", i, g.path, g.kind, w.path, w.kind)
			continue
		}
		key := g.path[strings.LastIndex(g.path, ".")+1:]
		if check, ok := own[key]; ok {
			if err := check(g.value); err != nil {
				t.Errorf("%s: %v", g.path, err)
			}
			continue
		}
		if g.value != w.value {
			t.Errorf("%s: v4 sends %q, the sample has %q", g.path, g.value, w.value)
		}
	}
}

func v4Correlator(s string) error {
	c, err := domain.ParseCorrelator(s)
	if err != nil || c.Legacy() {
		return fmt.Errorf("%q isn't a v4 correlator", s)
	}
	return nil
}

func v4DLRURL(s string) error {
	if s != testDLRURL {
		return fmt.Errorf("%q isn't v4's DLR endpoint", s)
	}
	return nil
}

func str(t *testing.T, m map[string]any, k string) string {
	t.Helper()
	s, ok := m[k].(string)
	if !ok {
		t.Fatalf("sample field %s is %T, not a string", k, m[k])
	}
	return s
}

func num(t *testing.T, m map[string]any, k string) int64 {
	t.Helper()
	var s string
	switch v := m[k].(type) {
	case json.Number:
		s = v.String()
	case string:
		s = v
	default:
		t.Fatalf("sample field %s is %T", k, m[k])
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("sample field %s: %v", k, err)
	}
	return n
}

func parseV3Time(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation(v3Time, s, nairobi)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// TestContract_QuickMessage: a single send as the engine receives it from
// v4, against queues/vaspro_quick.message.json.
func TestContract_QuickMessage(t *testing.T) {
	sample := v3.LoadJSON(t, "queues/vaspro_quick.message.json")
	m := sample.Value.(map[string]any)
	h := QuickHandOff{
		Correlator: correlator(t, 100_000_000_000_003),
		CampaignID: num(t, m, "campaign_id"),
		Pages:      int(num(t, m, "message_pages")),
		SMSID:      str(t, m, "sms-id"),
		Network:    msisdn.Network(str(t, m, "network")),
		Recipient:  "+" + str(t, m, "recipients"),
		SenderID:   str(t, m, "short_code"),
		Text:       str(t, m, "message"),
		CreatedAt:  parseV3Time(t, str(t, m, "date_created")),
	}
	if num(t, m, "gateway") != num(t, m, "network_regex") {
		t.Fatalf("the sample's gateway isn't its network_regex: the adapter sends them equal (findings §3.1)")
	}
	// network_regex and alert_type come from KE's routing table, so the
	// field-by-field match below also checks the table against v3.

	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url)
	q, err := e.HandOffQuick(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	d := waitFor(t, fake, 1)[0]
	if d.Base != string(q) || !slices.Contains(quickSlots[:], q) {
		t.Fatalf("arrived on %s, chosen %s", d.Base, q)
	}
	matchSample(t, sample.Raw, d.Body, map[string]func(string) error{
		"outbox_id": v4Correlator,
		"dlr_url":   v4DLRURL,
	})
}

// TestContract_OutboxAPIMessage: a batch as the engine receives it, against
// queues/vaspro_outbox_api.message.json.
func TestContract_OutboxAPIMessage(t *testing.T) {
	sample := v3.LoadJSON(t, "queues/vaspro_outbox_api.message.json")
	m := sample.Value.(map[string]any)
	var items []BatchItem
	for i := 0; ; i++ {
		raw, ok := m[strconv.Itoa(i)]
		if !ok {
			break
		}
		it := raw.(map[string]any)
		items = append(items, BatchItem{
			Correlator: correlator(t, 100_000_000_000_000+int64(i)),
			Recipient:  "+" + str(t, it, "msisdn"),
			Network:    msisdn.Network(str(t, it, "network")),
			Text:       str(t, it, "message"),
			SenderID:   str(t, it, "short_code"),
			SendAt:     parseV3Time(t, str(t, it, "send_time")),
		})
	}
	if len(items) == 0 || len(m) != len(items)+1 {
		t.Fatalf("the sample has %d keys and %d items: want campaignId plus \"0\"…", len(m), len(items))
	}

	// The sample has an Airtel item, a placeholder in KE's table: a test
	// table configures it, since batch items carry no routing values.
	routes := testRoutes(t)
	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url, func(c *EngineConfig) { c.Routes = &routes })
	if n, err := e.HandOffBatch(context.Background(), num(t, m, "campaignId"), items); err != nil || n != len(items) {
		t.Fatalf("HandOffBatch = %d, %v", n, err)
	}
	d := waitFor(t, fake, 1)[0]
	if d.Base != string(QueueOutboxAPI) {
		t.Fatalf("arrived on %s", d.Base)
	}
	matchSample(t, sample.Raw, d.Body, map[string]func(string) error{"correlator": v4Correlator})
}

// TestContract_Topology: the names, exchange and delivery mode v4 uses
// are queues/amqp-topology.json's, and VASPRO_BULK_COMPOSE is never one
// of them.
func TestContract_Topology(t *testing.T) {
	s := v3.LoadJSON(t, "queues/amqp-topology.json")
	var topo struct {
		VHost  string `json:"vhost"`
		Naming struct {
			Queue, Exchange string
			RoutingKey      string `json:"routing_key"`
		} `json:"naming"`
		Exchange struct {
			Type    string `json:"type"`
			Durable bool   `json:"durable"`
		} `json:"exchange"`
		Message struct {
			DeliveryMode uint8 `json:"delivery_mode"`
		} `json:"message"`
		Names []string `json:"names"`
	}
	if err := json.Unmarshal(s.Raw, &topo); err != nil {
		t.Fatal(err)
	}
	if topo.Exchange.Type != amqp.ExchangeDirect || !topo.Exchange.Durable {
		t.Fatalf("the sample's exchange is %+v; the adapter's passive check and the fake assume durable direct", topo.Exchange)
	}
	if topo.Message.DeliveryMode != amqp.Persistent {
		t.Fatalf("the sample's delivery_mode is %d; the adapter publishes %d", topo.Message.DeliveryMode, amqp.Persistent)
	}
	name := func(pattern, base string) string { return strings.ReplaceAll(pattern, "<NAME>", base) }
	for _, q := range AllowedQueues() {
		if !slices.Contains(topo.Names, string(q)) {
			t.Errorf("%s isn't one of v3's queues", q)
		}
		if q.Queue() != name(topo.Naming.Queue, string(q)) ||
			q.Exchange() != name(topo.Naming.Exchange, string(q)) ||
			q.RoutingKey() != name(topo.Naming.RoutingKey, string(q)) {
			t.Errorf("%s's names %s %s %s don't follow %+v", q, q.Queue(), q.Exchange(), q.RoutingKey(), topo.Naming)
		}
	}
	if !slices.Contains(topo.Names, "VASPRO_BULK_COMPOSE") {
		t.Fatalf("the sample no longer lists VASPRO_BULK_COMPOSE; check the next assertion still means something")
	}
	if allowed("VASPRO_BULK_COMPOSE") {
		t.Fatalf("v4 may publish to VASPRO_BULK_COMPOSE")
	}
	if topo.VHost != "/" {
		t.Fatalf("the sample's vhost is %q; the engine URL must name it", topo.VHost)
	}
}

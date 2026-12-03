// Package smsengine is a fake of the existing SMS engine's RabbitMQ side
// (system design §5.2, ADR 0014), for tests against a real broker from
// platform/testkit.
//
// It sets up v3's topology as findings §2 describes it: for each base name,
// a durable direct exchange <NAME>_EXCHANGE and a durable queue
// <NAME>_QUEUE, bound with an empty routing key (the binding v3 itself
// declares) and with <NAME>_ROUTE (the one v3's publishes need, made by
// the engine or by hand). Then it consumes every queue and records each
// delivery as it arrived. v4's adapter declares nothing, so tests need this
// to exist first.
//
// WithReports makes it answer each quick hand-off with delivery reports
// (task 7.9), as v3's /v3/callback/create query on the hand-off's
// dlr_url: type, message_id (the outbox_id, v4's correlator), MSISDN,
// from, dlrvalue. That the engine appends message_id to dlr_url is an
// assumption until ADR 0014's question 4 is answered (OQ-28).
package smsengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Names gives a base name's queue, exchange and routing key, upper-cased
// as v3 does.
func Names(base string) (queue, exchange, routingKey string) {
	return base + "_QUEUE", base + "_EXCHANGE", base + "_ROUTE"
}

// Delivery is one message as the engine received it.
type Delivery struct {
	Base         string // the base name, e.g. VASPRO_QUICK_1
	Exchange     string
	RoutingKey   string
	DeliveryMode uint8
	ContentType  string
	Headers      amqp.Table
	Body         []byte
}

type config struct {
	noRoute   map[string]bool
	queueArgs map[string]amqp.Table
	script    func(Delivery) []Report
	deliver   func(dlrURL string, query url.Values) error
	countOnly bool
}

// Report is one delivery report the fake sends back: Kannel's type and
// its dlrvalue text.
type Report struct {
	Type     int
	DLRValue string
}

// WithReports answers each hand-off that has a dlr_url with script's
// reports, in order, through deliver (the test's HTTP call to v4).
func WithReports(script func(Delivery) []Report, deliver func(dlrURL string, query url.Values) error) Option {
	return func(c *config) { c.script, c.deliver = script, deliver }
}

// Option changes the topology the fake sets up.
type Option func(*config)

// WithoutRouteBinding leaves out the <NAME>_ROUTE binding, as on a broker
// where only v3's own empty-key binding exists: a publish with the route
// key then reaches no queue (findings §2's "Important").
func WithoutRouteBinding(bases ...string) Option {
	return func(c *config) {
		for _, b := range bases {
			c.noRoute[b] = true
		}
	}
}

// WithQueueArgs declares a queue with arguments, e.g. a reject-publish
// limit so the broker nacks publishes.
func WithQueueArgs(base string, args amqp.Table) Option {
	return func(c *config) { c.queueArgs[base] = args }
}

// CountOnly keeps no deliveries, only how many messages arrived and how
// many hand-off items they held (a quick message is one; a
// VASPRO_OUTBOX_API batch its numbered items), for load tests.
func CountOnly() Option { return func(c *config) { c.countOnly = true } }

// Counted is CountOnly's totals.
func (e *Engine) Counted() (messages, items int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.messages, e.items
}

// Engine is a running fake.
type Engine struct {
	ch *amqp.Channel

	cfg config

	mu         sync.Mutex
	messages   int
	items      int
	deliveries []Delivery
	reportErrs []error
	changed    chan struct{}
}

// Start declares the topology for bases on conn and starts consuming.
func Start(conn *amqp.Connection, bases []string, opts ...Option) (*Engine, error) {
	cfg := config{noRoute: map[string]bool{}, queueArgs: map[string]amqp.Table{}}
	for _, o := range opts {
		o(&cfg)
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("smsengine: channel: %w", err)
	}
	e := &Engine{ch: ch, cfg: cfg, changed: make(chan struct{})}
	for _, base := range bases {
		queue, exchange, route := Names(base)
		if err := ch.ExchangeDeclare(exchange, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
			return nil, fmt.Errorf("smsengine: exchange %s: %w", exchange, err)
		}
		if _, err := ch.QueueDeclare(queue, true, false, false, false, cfg.queueArgs[base]); err != nil {
			return nil, fmt.Errorf("smsengine: queue %s: %w", queue, err)
		}
		if err := ch.QueueBind(queue, "", exchange, false, nil); err != nil {
			return nil, fmt.Errorf("smsengine: bind %s: %w", queue, err)
		}
		if !cfg.noRoute[base] {
			if err := ch.QueueBind(queue, route, exchange, false, nil); err != nil {
				return nil, fmt.Errorf("smsengine: bind %s to %s: %w", queue, route, err)
			}
		}
		msgs, err := ch.Consume(queue, "", true, false, false, false, nil)
		if err != nil {
			return nil, fmt.Errorf("smsengine: consume %s: %w", queue, err)
		}
		go e.record(base, msgs)
	}
	return e, nil
}

func (e *Engine) record(base string, msgs <-chan amqp.Delivery) {
	for m := range msgs {
		if e.cfg.countOnly {
			n := 1
			var batch map[string]json.RawMessage
			if json.Unmarshal(m.Body, &batch) == nil {
				if _, ok := batch["campaignId"]; ok {
					n = len(batch) - 1
				}
			}
			e.mu.Lock()
			e.messages++
			e.items += n
			close(e.changed)
			e.changed = make(chan struct{})
			e.mu.Unlock()
			continue
		}
		d := Delivery{
			Base:         base,
			Exchange:     m.Exchange,
			RoutingKey:   m.RoutingKey,
			DeliveryMode: m.DeliveryMode,
			ContentType:  m.ContentType,
			Headers:      m.Headers,
			Body:         m.Body,
		}
		e.mu.Lock()
		e.deliveries = append(e.deliveries, d)
		close(e.changed)
		e.changed = make(chan struct{})
		e.mu.Unlock()
		e.answer(d)
	}
}

// answer sends the scripted reports for a quick hand-off.
func (e *Engine) answer(d Delivery) {
	if e.cfg.script == nil {
		return
	}
	var quick struct {
		OutboxID   string `json:"outbox_id"`
		Recipients string `json:"recipients"`
		ShortCode  string `json:"short_code"`
		DLRURL     string `json:"dlr_url"`
	}
	if err := json.Unmarshal(d.Body, &quick); err != nil || quick.DLRURL == "" {
		return
	}
	for _, r := range e.cfg.script(d) {
		q := url.Values{
			"from": {quick.ShortCode}, "type": {strconv.Itoa(r.Type)}, "MSISDN": {quick.Recipients},
			"dlrvalue": {r.DLRValue}, "message_id": {quick.OutboxID},
		}
		if err := e.cfg.deliver(quick.DLRURL, q); err != nil {
			e.mu.Lock()
			e.reportErrs = append(e.reportErrs, err)
			e.mu.Unlock()
		}
	}
}

// ReportErrors is every report v4 didn't take.
func (e *Engine) ReportErrors() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]error(nil), e.reportErrs...)
}

// Deliveries is everything received so far, in arrival order.
func (e *Engine) Deliveries() []Delivery {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Delivery(nil), e.deliveries...)
}

// WaitFor returns once at least n deliveries have arrived, or ctx ends.
func (e *Engine) WaitFor(ctx context.Context, n int) ([]Delivery, error) {
	for {
		e.mu.Lock()
		if len(e.deliveries) >= n {
			out := append([]Delivery(nil), e.deliveries...)
			e.mu.Unlock()
			return out, nil
		}
		changed := e.changed
		got := len(e.deliveries)
		e.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("smsengine: %d of %d deliveries arrived", got, n), ctx.Err())
		}
	}
}

// Close stops consuming.
func (e *Engine) Close() error { return e.ch.Close() }

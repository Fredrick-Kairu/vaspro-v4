// Package adapters holds messaging's outbound integrations, each behind
// an interface.
package adapters

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// SMSEngine hands messages to the existing SMS engine exactly as v3 does
// (system design §5.2, ADR 0014). The engine does the sending; v4 has
// already checked, charged and routed each message.
type SMSEngine interface {
	// HandOffQuick publishes one message to the VASPRO_QUICK family and
	// returns the queue it chose.
	HandOffQuick(ctx context.Context, h QuickHandOff) (QueueName, error)
	// HandOffBatch publishes a campaign's messages to VASPRO_OUTBOX_API in
	// messages of at most BatchSize items, and returns how many items went
	// out before any failure, so the caller retries only the rest.
	HandOffBatch(ctx context.Context, campaignID int64, items []BatchItem) (int, error)
}

var (
	// ErrInvalidHandOff is a hand-off v4 must not send: refused before
	// the broker.
	ErrInvalidHandOff = errors.New("sms engine: invalid hand-off")
	// ErrQueueNotAllowed is a queue v4 never publishes to, such as
	// VASPRO_BULK_COMPOSE.
	ErrQueueNotAllowed = errors.New("sms engine: queue not allowed")
	// ErrWrongEnvironment is a sandbox message handed to the engine, or a
	// live one to the sandbox simulator (task 7.13): refused outright. It
	// is environment.ErrWrong too (task 8.2a).
	ErrWrongEnvironment = fmt.Errorf("sms engine: message from the other environment: %w", environment.ErrWrong)
	// ErrTopologyMissing is an exchange or queue missing on the broker at
	// startup. v4 declares nothing on the engine's broker.
	ErrTopologyMissing = errors.New("sms engine: broker topology missing")
	// ErrNotRouted is a publish the broker returned: no queue is bound to
	// its routing key, so the engine would never see it.
	ErrNotRouted = errors.New("sms engine: message not routed to a queue")
	// ErrNacked is a publish the broker refused.
	ErrNacked = errors.New("sms engine: broker refused the message")
	// ErrBrokerUnavailable is a hand-off that never left: the broker
	// couldn't be dialled or gave no channel. Nothing was published, so it
	// says nothing about the message.
	ErrBrokerUnavailable = errors.New("sms engine: broker unavailable")
	// ErrUnconfirmed is a publish whose outcome is unknown: no confirm
	// arrived before the deadline or the channel failed. It may have
	// reached the engine.
	ErrUnconfirmed = errors.New("sms engine: publish not confirmed")
)

// EngineConfig configures the adapter.
type EngineConfig struct {
	// URL is the engine's RabbitMQ (amqp:// or amqps://), from the secrets
	// store.
	URL string
	// DLRURL is v4's own delivery-report endpoint, sent as every dlr_url.
	// Never a client's URL (ADR 0014, recommendation 4).
	DLRURL string
	// TimeZone formats date_created and send_time, as v3 sent them in
	// Nairobi time: the pack's zone.
	TimeZone *time.Location
	// BatchSize is the most items in one VASPRO_OUTBOX_API message.
	BatchSize int
	// Channels is the channel pool's size on the one connection.
	Channels int
	// PublishTimeout bounds a publish and its confirm.
	PublishTimeout time.Duration
	// Routes gives each network's routing fields; nil is Kenya's table
	// (internal/routing). A network with no entry, or a placeholder, is
	// refused with routing.ErrRouteNotConfigured.
	Routes *routing.Table
}

// DefaultEngineConfig has the defaults; URL, DLRURL and TimeZone have
// none.
func DefaultEngineConfig() EngineConfig {
	return EngineConfig{BatchSize: 500, Channels: 8, PublishTimeout: 10 * time.Second}
}

// Validate checks the settings without dialling, so a service can refuse
// them at startup while the broker is still down.
func (c EngineConfig) Validate() error {
	switch {
	case c.URL == "":
		return errors.New("sms engine: no broker URL")
	case c.TimeZone == nil:
		return errors.New("sms engine: no time zone")
	case c.BatchSize < 1:
		return errors.New("sms engine: batch size must be at least 1")
	case c.Channels < 1:
		return errors.New("sms engine: at least one channel")
	case c.PublishTimeout <= 0:
		return errors.New("sms engine: no publish timeout")
	}
	u, err := url.Parse(c.DLRURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("sms engine: the DLR URL must be v4's absolute https endpoint, with no credentials")
	}
	return nil
}

// publisher is the broker side, an AMQP publisher in production.
type publisher interface {
	publish(ctx context.Context, q QueueName, body []byte) error
	close() error
}

// Engine is the SMS engine adapter.
type Engine struct {
	pub       publisher
	routes    routing.Table
	dlrURL    string
	loc       *time.Location
	batchSize int
}

var _ SMSEngine = (*Engine)(nil)

// NewEngine connects to the engine's broker and checks, by passive
// declares only, that every exchange and queue it publishes to exists. It
// refuses to start otherwise.
func NewEngine(ctx context.Context, cfg EngineConfig) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	routes, err := routesOrKE(cfg.Routes)
	if err != nil {
		return nil, err
	}
	pub, err := newAMQPPublisher(ctx, cfg.URL, cfg.Channels, cfg.PublishTimeout)
	if err != nil {
		return nil, err
	}
	return &Engine{pub: pub, routes: routes, dlrURL: cfg.DLRURL, loc: cfg.TimeZone, batchSize: cfg.BatchSize}, nil
}

func routesOrKE(t *routing.Table) (routing.Table, error) {
	if t != nil {
		return *t, nil
	}
	return routing.KE()
}

// Close closes the connection.
func (e *Engine) Close() error { return e.pub.close() }

// HandOffQuick implements SMSEngine.
func (e *Engine) HandOffQuick(ctx context.Context, h QuickHandOff) (QueueName, error) {
	if h.Sandbox {
		return "", fmt.Errorf("%w: %s is a sandbox message", ErrWrongEnvironment, h.Correlator)
	}
	route, err := e.routes.For(h.Network)
	if err != nil {
		return "", fmt.Errorf("sms engine: %s: %w", h.Correlator, err)
	}
	body, err := quickBody(h, route, e.dlrURL, e.loc)
	if err != nil {
		return "", err
	}
	q := QuickQueueFor(h.Correlator, route.V3Network, route.NetworkRegex)
	if err := e.pub.publish(ctx, q, body); err != nil {
		return "", fmt.Errorf("sms engine: hand-off of %s to %s: %w", h.Correlator, q, err)
	}
	return q, nil
}

// HandOffBatch implements SMSEngine. Every item is checked before the
// first message goes out.
func (e *Engine) HandOffBatch(ctx context.Context, campaignID int64, items []BatchItem) (int, error) {
	if len(items) == 0 {
		return 0, fmt.Errorf("%w: an empty batch", ErrInvalidHandOff)
	}
	for _, it := range items {
		if it.Sandbox {
			return 0, fmt.Errorf("%w: %s is a sandbox message", ErrWrongEnvironment, it.Correlator)
		}
	}
	var bodies [][]byte
	for start := 0; start < len(items); start += e.batchSize {
		end := min(start+e.batchSize, len(items))
		body, err := outboxAPIBody(campaignID, items[start:end], e.routes, e.loc)
		if err != nil {
			return 0, err
		}
		bodies = append(bodies, body)
	}
	sent := 0
	for i, body := range bodies {
		if err := e.pub.publish(ctx, QueueOutboxAPI, body); err != nil {
			return sent, fmt.Errorf("sms engine: batch message %d of %d: %w", i+1, len(bodies), err)
		}
		sent += min(e.batchSize, len(items)-sent)
	}
	return sent, nil
}

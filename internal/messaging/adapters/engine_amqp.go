package adapters

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// amqpPublisher publishes to the engine's broker over one long-lived
// connection with a pool of confirm-mode channels (ADR 0014,
// recommendation 6). v3 opened a connection per message, with no confirms
// and no mandatory flag, so an unrouted message vanished (findings §2).
//
// Every publish is mandatory and confirmed: a basic.return is
// ErrNotRouted, a nack ErrNacked, and anything that leaves the outcome
// unknown ErrUnconfirmed. It never declares or binds anything.
type amqpPublisher struct {
	url     string
	timeout time.Duration
	slots   chan struct{}    // at most cap(slots) publishes at once
	idle    chan *pubChannel // channels ready for reuse

	mu     sync.Mutex
	conn   *amqp.Connection
	closed bool

	// For tests: connections dialled and channels opened.
	dials, channelsOpened atomic.Int64
}

type pubChannel struct {
	conn    *amqp.Connection
	ch      *amqp.Channel
	returns chan amqp.Return
}

func newAMQPPublisher(ctx context.Context, url string, channels int, timeout time.Duration) (*amqpPublisher, error) {
	p := &amqpPublisher{
		url:     url,
		timeout: timeout,
		slots:   make(chan struct{}, channels),
		idle:    make(chan *pubChannel, channels),
	}
	conn, err := p.connection()
	if err != nil {
		return nil, err
	}
	if err := checkTopology(ctx, conn); err != nil {
		_ = p.close()
		return nil, err
	}
	return p, nil
}

// checkTopology passively declares every exchange and queue v4 publishes
// to. A passive declare creates nothing; a missing one fails it (and
// closes its channel, so each check gets its own).
func checkTopology(ctx context.Context, conn *amqp.Connection) error {
	var missing []string
	check := func(what string, declare func(*amqp.Channel) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, err := conn.Channel()
		if err != nil {
			return fmt.Errorf("sms engine: channel: %w", err)
		}
		defer func() { _ = ch.Close() }()
		var amqpErr *amqp.Error
		if err := declare(ch); errors.As(err, &amqpErr) && amqpErr.Code == amqp.NotFound {
			missing = append(missing, what)
		} else if err != nil {
			return fmt.Errorf("sms engine: checking %s: %w", what, err)
		}
		return nil
	}
	for _, q := range AllowedQueues() {
		if err := check("exchange "+q.Exchange(), func(ch *amqp.Channel) error {
			return ch.ExchangeDeclarePassive(q.Exchange(), amqp.ExchangeDirect, true, false, false, false, nil)
		}); err != nil {
			return err
		}
		if err := check("queue "+q.Queue(), func(ch *amqp.Channel) error {
			_, err := ch.QueueDeclarePassive(q.Queue(), true, false, false, false, nil)
			return err
		}); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrTopologyMissing, strings.Join(missing, ", "))
	}
	return nil
}

// connection returns the open connection, dialling again if it was lost.
func (p *amqpPublisher) connection() (*amqp.Connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("sms engine: publisher closed")
	}
	if p.conn != nil && !p.conn.IsClosed() {
		return p.conn, nil
	}
	conn, err := amqp.Dial(p.url)
	if err != nil {
		return nil, fmt.Errorf("%w: dialling the broker: %w", ErrBrokerUnavailable, err)
	}
	p.dials.Add(1)
	p.conn = conn
	return conn, nil
}

// channel takes an idle channel on the current connection or opens one.
func (p *amqpPublisher) channel() (*pubChannel, error) {
	conn, err := p.connection()
	if err != nil {
		return nil, err
	}
	for {
		select {
		case pc := <-p.idle:
			if pc.conn == conn && !pc.ch.IsClosed() {
				return pc, nil
			}
			_ = pc.ch.Close()
			continue
		default:
		}
		break
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("%w: opening a channel: %w", ErrBrokerUnavailable, err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("%w: confirm mode: %w", ErrBrokerUnavailable, err)
	}
	p.channelsOpened.Add(1)
	// One publish is in flight per channel, so at most one return; the
	// buffer lets the connection's reader deliver it before the ack.
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	return &pubChannel{conn: conn, ch: ch, returns: returns}, nil
}

func (p *amqpPublisher) release(pc *pubChannel) {
	select {
	case p.idle <- pc:
	default:
		_ = pc.ch.Close()
	}
}

func (p *amqpPublisher) publish(ctx context.Context, q QueueName, body []byte) error {
	if !allowed(q) {
		return fmt.Errorf("%w: %q", ErrQueueNotAllowed, q)
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%w: waiting for a channel: %w", ErrBrokerUnavailable, ctx.Err())
	}
	defer func() { <-p.slots }()

	pc, err := p.channel()
	if err != nil {
		return err // nothing was published
	}
	dc, err := pc.ch.PublishWithDeferredConfirmWithContext(ctx, q.Exchange(), q.RoutingKey(), true, false,
		amqp.Publishing{DeliveryMode: amqp.Persistent, Body: body})
	if errors.Is(err, amqp.ErrClosed) { // refused before anything was written
		_ = pc.ch.Close()
		return fmt.Errorf("%w: %w", ErrBrokerUnavailable, err)
	}
	if err != nil {
		_ = pc.ch.Close()
		return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	ack, err := dc.WaitContext(ctx)
	if err != nil {
		_ = pc.ch.Close() // a late confirm would be read as the next publish's
		return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	select {
	case r := <-pc.returns:
		p.release(pc)
		return fmt.Errorf("%w: %s on %s (%d %s)", ErrNotRouted, q.RoutingKey(), q.Exchange(), r.ReplyCode, r.ReplyText)
	default:
	}
	if !ack {
		if pc.ch.IsClosed() { // closing nacks every pending confirm
			return fmt.Errorf("%w: the channel closed", ErrUnconfirmed)
		}
		p.release(pc)
		return ErrNacked
	}
	p.release(pc)
	return nil
}

func (p *amqpPublisher) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.conn == nil || p.conn.IsClosed() {
		return nil
	}
	return p.conn.Close()
}

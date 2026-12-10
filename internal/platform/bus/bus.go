// Package bus wraps NATS JetStream: durable publish, durable consumers
// with retries, and a hand-rolled dead-letter subject (OD-01; JetStream
// has no built-in "move failed messages to this subject" config at the
// client API level, so Consume implements it directly).
package bus

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Bus is a connected NATS JetStream client.
type Bus struct {
	nc *nats.Conn
	js jetstream.JetStream
}

// Connect dials url and wraps it with JetStream. nats.go's Connect has
// no context-based variant; ctx is accepted anyway for consistency with
// every other platform/* constructor (db.NewPool, cache.New's callers).
func Connect(_ context.Context, url string) (*Bus, error) {
	nc, err := nats.Connect(url)
	if err != nil {
		return nil, fmt.Errorf("bus: connecting: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("bus: wrapping jetstream: %w", err)
	}
	return &Bus{nc: nc, js: js}, nil
}

// Close closes the underlying connection.
func (b *Bus) Close() { b.nc.Close() }

// Publish sends data on subject through JetStream. Satisfies
// platform/outbox.Publisher directly.
func (b *Bus) Publish(ctx context.Context, subject string, data []byte) error {
	if _, err := b.js.Publish(ctx, subject, data); err != nil {
		return fmt.Errorf("bus: publishing to %s: %w", subject, err)
	}
	return nil
}

// EnsureStream creates or updates a stream named name covering subjects.
// Idempotent — safe to call on every service start-up.
func (b *Bus) EnsureStream(ctx context.Context, name string, subjects []string) error {
	_, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     name,
		Subjects: subjects,
	})
	if err != nil {
		return fmt.Errorf("bus: ensuring stream %s: %w", name, err)
	}
	return nil
}

// ConsumeConfig configures a durable pull consumer.
type ConsumeConfig struct {
	Stream        string
	Durable       string
	FilterSubject string
	// FilterSubjects, instead of FilterSubject, takes several subjects
	// (NATS 2.10+): a stream's event families without its dead letters,
	// say. Setting both is an error.
	FilterSubjects []string
	AckWait        time.Duration
	// MaxDeliver is how many times a message is attempted (including the
	// first) before it's dead-lettered (or, with DeadLetterSubject
	// empty, simply stops being redelivered by JetStream itself).
	MaxDeliver int
	// DeadLetterSubject, if set, receives the raw message body as-is on
	// the final failed attempt, published before the original is Term'd.
	DeadLetterSubject string
}

// Consume creates or binds a durable consumer per cfg and runs handle for
// every message it delivers. handle returning nil Acks the message;
// returning an error Naks it for redelivery, unless this was the final
// attempt allowed by cfg.MaxDeliver, in which case the message is
// published to cfg.DeadLetterSubject (if set) and Term'd instead of
// Nak'd — ending redelivery regardless of what MaxDeliver would
// otherwise still allow.
func (b *Bus) Consume(ctx context.Context, cfg ConsumeConfig, handle func(ctx context.Context, data []byte) error) (jetstream.ConsumeContext, error) {
	if cfg.FilterSubject != "" && len(cfg.FilterSubjects) > 0 {
		return nil, fmt.Errorf("bus: consumer %s: FilterSubject and FilterSubjects both set", cfg.Durable)
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, cfg.Stream, jetstream.ConsumerConfig{
		Durable:        cfg.Durable,
		AckPolicy:      jetstream.AckExplicitPolicy,
		AckWait:        cfg.AckWait,
		MaxDeliver:     cfg.MaxDeliver,
		FilterSubject:  cfg.FilterSubject,
		FilterSubjects: cfg.FilterSubjects,
	})
	if err != nil {
		return nil, fmt.Errorf("bus: creating consumer %s on %s: %w", cfg.Durable, cfg.Stream, err)
	}

	cc, err := consumer.Consume(func(msg jetstream.Msg) {
		err := handle(ctx, msg.Data())
		switch {
		case err == nil:
			_ = msg.Ack()
		case errors.Is(err, ErrDeadLetter):
			b.deadLetter(ctx, cfg, msg)
		default:
			b.retryOrDeadLetter(ctx, cfg, msg)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("bus: starting consume on %s: %w", cfg.Durable, err)
	}
	return cc, nil
}

// BatchConfig sizes ConsumeBatch's batches: up to Max messages, or
// whatever arrived within Wait.
type BatchConfig struct {
	Max  int
	Wait time.Duration
}

// Message is one message in a batch, with the subject it was published
// on.
type Message struct {
	Subject string
	Data    []byte
}

// ConsumeBatch runs a durable pull consumer per cfg until ctx ends,
// handing handle up to batch.Max messages at a time (fewer once
// batch.Wait has passed). handle returning nil acks the whole batch
// only then, so a batch is never lost to a failed write; an error naks
// every message for redelivery, except one on its last attempt allowed
// by cfg.MaxDeliver, which goes to cfg.DeadLetterSubject (if set) and is
// Term'd, as in Consume. It returns an error only if the consumer can't
// be created (its stream doesn't exist, say).
func (b *Bus) ConsumeBatch(ctx context.Context, cfg ConsumeConfig, batch BatchConfig, handle func(ctx context.Context, msgs []Message) error) error {
	if cfg.FilterSubject != "" && len(cfg.FilterSubjects) > 0 {
		return fmt.Errorf("bus: consumer %s: FilterSubject and FilterSubjects both set", cfg.Durable)
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, cfg.Stream, jetstream.ConsumerConfig{
		Durable:        cfg.Durable,
		AckPolicy:      jetstream.AckExplicitPolicy,
		AckWait:        cfg.AckWait,
		MaxDeliver:     cfg.MaxDeliver,
		FilterSubject:  cfg.FilterSubject,
		FilterSubjects: cfg.FilterSubjects,
	})
	if err != nil {
		return fmt.Errorf("bus: creating consumer %s on %s: %w", cfg.Durable, cfg.Stream, err)
	}
	for ctx.Err() == nil {
		fetched, err := consumer.Fetch(batch.Max, jetstream.FetchMaxWait(batch.Wait))
		if err != nil {
			// The server is unreachable for now; Fetch has no wait of
			// its own on this path, so pause before trying again.
			select {
			case <-ctx.Done():
			case <-time.After(batch.Wait):
			}
			continue
		}
		var msgs []jetstream.Msg
		for m := range fetched.Messages() {
			msgs = append(msgs, m)
		}
		if len(msgs) == 0 {
			continue
		}
		out := make([]Message, len(msgs))
		for i, m := range msgs {
			out[i] = Message{Subject: m.Subject(), Data: m.Data()}
		}
		if err := handle(ctx, out); err == nil {
			for _, m := range msgs {
				_ = m.Ack()
			}
			continue
		}
		for _, m := range msgs {
			b.retryOrDeadLetter(ctx, cfg, m)
		}
	}
	return nil
}

// retryOrDeadLetter naks m for redelivery, or, on its last allowed
// attempt, dead-letters and Terms it.
func (b *Bus) retryOrDeadLetter(ctx context.Context, cfg ConsumeConfig, m jetstream.Msg) {
	if cfg.MaxDeliver > 0 {
		if meta, err := m.Metadata(); err == nil && meta.NumDelivered >= uint64(cfg.MaxDeliver) {
			b.deadLetter(ctx, cfg, m)
			return
		}
	}
	_ = m.Nak()
}

// ErrDeadLetter, wrapped in a Consume handler's error, says the message
// can never be handled: it goes to the dead-letter subject at once,
// with no redelivery (task 8.2d).
var ErrDeadLetter = errors.New("bus: the message can't be handled; dead-lettered")

// deadLetter publishes m to cfg.DeadLetterSubject (if set) and Terms it.
func (b *Bus) deadLetter(ctx context.Context, cfg ConsumeConfig, m jetstream.Msg) {
	if cfg.DeadLetterSubject != "" {
		_ = b.Publish(ctx, cfg.DeadLetterSubject, m.Data())
	}
	_ = m.Term()
}

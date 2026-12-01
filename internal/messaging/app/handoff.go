package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

// systemRole moves messages across clients (data model §11).
const systemRole = "messaging_system"

// smsIDTag is sent as v3's sms-id, the caller tag v3 set to its PHP
// function's name. What v4 should send is ADR 0014's question 13.
const smsIDTag = "VASPRO_V4"

// handOffParallel bounds a pass's publishes in flight: the adapter's
// default channel pool.
const handOffParallel = 8

// HandOffConfig sets the hand-off worker's pass.
type HandOffConfig struct {
	// BatchSize is the most messages one pass claims.
	BatchSize int
	// MaxAttempts is the pack's sms.handoff_attempts.
	MaxAttempts int
	// Environment is the messages the pass claims: live for the engine
	// (the default), sandbox for the simulator (task 7.13).
	Environment string
}

// HandOffResult counts one pass.
type HandOffResult struct {
	Claimed, Sent, Retrying, Failed int
	// BrokerDown: the engine's broker couldn't be reached. The messages
	// it touched wait, with no attempt counted.
	BrokerDown bool
}

// outcome is one message's hand-off.
type outcome struct {
	queue string
	err   error
	// skipped: never published (the broker was down), so nothing is
	// recorded for it.
	skipped bool
}

// HandOff hands due single messages to the SMS engine (task 7.8, data
// model §11): accepted ones, and queued ones whose window has opened. As
// messaging_system, in one transaction holding their rows (SKIP LOCKED,
// so replicas share the work): each is published with its correlator,
// then sent on a confirm; retried on a refusal, a return or an
// unconfirmed publish, up to MaxAttempts, then failed RTE-6002 with its
// hold released. A broker that can't be reached counts against no
// message: they wait, and an alert is logged once until it's back.
func (s *Service) HandOff(ctx context.Context, engine adapters.SMSEngine, cfg HandOffConfig) (HandOffResult, error) {
	if cfg.BatchSize < 1 || cfg.MaxAttempts < 1 {
		return HandOffResult{}, errors.New("app: a hand-off batch and attempts must be at least 1")
	}
	var res HandOffResult
	var released []uuid.UUID
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		env := cfg.Environment
		if env == "" {
			env = EnvLive
		}
		rows, err := q.ClaimDueMessages(ctx, store.ClaimDueMessagesParams{Now: s.Clock.Now(), BatchSize: int32(cfg.BatchSize), Environment: env}) //nolint:gosec // a configured batch
		if err != nil {
			return fmt.Errorf("claiming messages: %w", err)
		}
		res = HandOffResult{Claimed: len(rows)}
		outs := s.publish(ctx, engine, rows)
		now := s.Clock.Now()
		var moved []uuid.UUID // sent or failed: their events
		for i, r := range rows {
			o := outs[i]
			if o.skipped {
				res.BrokerDown = true
				continue
			}
			attempt := r.HandoffAttempts + 1
			kind, final, reason := classify(o.err, attempt, int32(cfg.MaxAttempts)) //nolint:gosec // a pack value, at most a few
			if err := s.logHandOff(ctx, q, r, o, attempt, kind); err != nil {
				return err
			}
			switch {
			case o.err == nil:
				// Claimed accepted or queued and locked since, so this moves it;
				// message.sent goes once, not again after a resubmission.
				err = q.MarkMessageSent(ctx, store.MarkMessageSentParams{ID: r.ID, Attempt: attempt, At: now})
				if !r.WasSent {
					moved = append(moved, r.ID)
				}
				res.Sent++
			case final:
				var n int64
				n, err = q.FailHandoff(ctx, store.FailHandoffParams{ID: r.ID, ReasonCode: text(string(reason)), Attempt: attempt, At: now})
				if n == 1 {
					released = append(released, r.ID)
					moved = append(moved, r.ID)
				}
				res.Failed++
			default:
				err = q.CountHandoffAttempt(ctx, store.CountHandoffAttemptParams{ID: r.ID, Attempt: attempt, At: now})
				res.Retrying++
			}
			if err != nil {
				return fmt.Errorf("recording the hand-off of %s: %w", r.ID, err)
			}
		}
		return messageEvents(ctx, q, moved, now)
	})
	if err != nil {
		return HandOffResult{}, fmt.Errorf("app: handing off: %w", err)
	}
	if len(released) > 0 {
		// A release the ledger misses is retried by the settlement sweep.
		if _, err := s.settle(ctx, released, len(released)); err != nil {
			s.Logger.ErrorContext(ctx, "messaging: releasing failed messages' holds; the sweep retries", "error", err)
		}
	}
	if cfg.Environment != EnvSandbox {
		s.alertBroker(ctx, res)
	}
	return res, nil
}

// publish hands each row off, up to handOffParallel at once. After the
// broker is found unreachable, the rest aren't tried.
func (s *Service) publish(ctx context.Context, engine adapters.SMSEngine, rows []store.ClaimDueMessagesRow) []outcome {
	outs := make([]outcome, len(rows))
	var down sync.Once
	stop := make(chan struct{})
	slots := make(chan struct{}, handOffParallel)
	var wg sync.WaitGroup
	for i, r := range rows {
		select {
		case <-stop:
			outs[i].skipped = true
			continue
		case slots <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			select {
			case <-stop:
				outs[i].skipped = true
				return
			default:
			}
			outs[i] = s.publishOne(ctx, engine, r)
			if outs[i].skipped {
				down.Do(func() { close(stop) })
			}
		}()
	}
	wg.Wait()
	return outs
}

func (s *Service) publishOne(ctx context.Context, engine adapters.SMSEngine, r store.ClaimDueMessagesRow) outcome {
	c, err := domain.NewCorrelator(r.Correlator)
	if err != nil {
		return outcome{queue: "none", err: fmt.Errorf("%w: %w", adapters.ErrInvalidHandOff, err)}
	}
	network := msisdn.Network(r.Network.String)
	o := outcome{queue: "none"}
	if route, err := s.Routes.For(network); err == nil {
		o.queue = string(adapters.QuickQueueFor(c, route.V3Network, route.NetworkRegex))
	}
	var q adapters.QueueName
	q, o.err = engine.HandOffQuick(ctx, adapters.QuickHandOff{
		Correlator: c, CampaignID: r.EngineID, Pages: int(r.Segments), SMSID: smsIDTag, Network: network,
		Recipient: r.Recipient.String, SenderID: r.SenderID, Text: r.Text.String, CreatedAt: r.CreatedAt,
		Sandbox: r.Environment == EnvSandbox,
	})
	if q != "" {
		o.queue = string(q) // what took it: the engine's queue, or the simulator
	}
	o.skipped = errors.Is(o.err, adapters.ErrBrokerUnavailable)
	return o
}

// classify names an attempt's outcome for the log, whether it ends the
// message, and with which code.
func classify(err error, attempt, maxAttempts int32) (kind string, final bool, reason problem.Code) {
	last := attempt >= maxAttempts
	switch {
	case err == nil:
		return "confirmed", false, ""
	case errors.Is(err, routing.ErrRouteNotConfigured):
		return "refused", true, problem.RTE6001
	case errors.Is(err, adapters.ErrInvalidHandOff), errors.Is(err, adapters.ErrQueueNotAllowed), errors.Is(err, adapters.ErrWrongEnvironment):
		return "refused", true, problem.RTE6002
	case errors.Is(err, adapters.ErrNotRouted):
		return "not_routed", last, problem.RTE6002
	case errors.Is(err, adapters.ErrNacked):
		return "nacked", last, problem.RTE6002
	}
	// Unconfirmed, or anything unexpected: it may have reached the
	// engine, so it's retried with the same correlator.
	return "unconfirmed", last, problem.RTE6002
}

func (s *Service) logHandOff(ctx context.Context, q *store.Queries, r store.ClaimDueMessagesRow, o outcome, attempt int32, kind string) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	var msg string
	if o.err != nil {
		msg = o.err.Error() // the adapter's errors name the correlator and queue, never the number or text
		if len(msg) > 500 {
			msg = msg[:500]
		}
	}
	err = q.LogHandoff(ctx, store.LogHandoffParams{
		ID: id, TenantID: r.TenantID, MessageID: uuidOf(r.ID), Queue: o.queue,
		Attempt: attempt, Outcome: kind, Error: text(msg), At: s.Clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("logging the hand-off of %s: %w", r.ID, err)
	}
	if o.err != nil {
		s.Logger.WarnContext(ctx, "messaging: hand-off failed", "message_id", r.ID, "tenant_id", r.TenantID,
			"attempt", attempt, "outcome", kind, "error", o.err)
	}
	return nil
}

// alertBroker logs once when the broker becomes unreachable and once
// when it's back. Monitoring pages on the alert (Phase 16).
func (s *Service) alertBroker(ctx context.Context, res HandOffResult) {
	switch {
	case res.BrokerDown && s.engineDown.CompareAndSwap(false, true):
		s.Logger.ErrorContext(ctx, "messaging: the SMS engine's broker is unreachable; messages wait in v4",
			"alert", "sms_engine_unreachable")
	case !res.BrokerDown && res.Claimed > 0 && s.engineDown.CompareAndSwap(true, false):
		s.Logger.InfoContext(ctx, "messaging: SMS engine reachable again")
	}
}

func uuidOf(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

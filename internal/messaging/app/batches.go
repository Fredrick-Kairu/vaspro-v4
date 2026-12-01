package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// HandOffBatches hands campaigns' held batches to the engine's
// VASPRO_OUTBOX_API queue (task 7.11, ADR 0014 recommendation 3), at most
// batches a pass, as messaging_system in one transaction holding them
// (SKIP LOCKED). A batch goes whole, its messages sent on the confirm; a
// failed publish is retried whole with the same correlators up to
// MaxAttempts, then its messages fail RTE-6002 and its hold is released
// when they're all final. A broker that can't be reached counts against
// no batch, as single sends.
func (s *Service) HandOffBatches(ctx context.Context, engine adapters.SMSEngine, env string, batches, maxAttempts int) (HandOffResult, error) {
	if batches < 1 || maxAttempts < 1 {
		return HandOffResult{}, errors.New("app: batches and attempts must be at least 1")
	}
	var res HandOffResult
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		claimed, err := q.ClaimHeldBatches(ctx, store.ClaimHeldBatchesParams{Environment: env, BatchSize: int32(batches)}) //nolint:gosec // a configured number
		if err != nil {
			return fmt.Errorf("claiming batches: %w", err)
		}
		res.Claimed = len(claimed)
		for _, b := range claimed {
			msgs, err := q.ListBatchMessages(ctx, uuidOf(b.ID))
			if err != nil {
				return fmt.Errorf("reading batch %s: %w", b.ID, err)
			}
			items, err := batchItems(msgs, env == EnvSandbox)
			attempt := b.HandoffAttempts + 1
			if err == nil && len(items) > 0 {
				var n int
				n, err = engine.HandOffBatch(ctx, b.EngineID, items)
				if errors.Is(err, adapters.ErrBrokerUnavailable) && n == 0 {
					res.BrokerDown = true
					break
				}
				if err == nil && n < len(items) {
					err = fmt.Errorf("sms engine: %d of %d handed off", n, len(items))
				}
			}
			kind, final, reason := classify(err, attempt, int32(maxAttempts)) //nolint:gosec // a pack value
			if len(items) > 0 || err != nil {
				queue := string(adapters.QueueOutboxAPI)
				if env == EnvSandbox {
					queue = string(adapters.QueueSandbox)
				}
				if err := s.logBatchHandOff(ctx, q, b, queue, attempt, kind, err); err != nil {
					return err
				}
			}
			now := s.Clock.Now()
			switch {
			case err == nil:
				moved, merr := q.SendBatchMessages(ctx, store.SendBatchMessagesParams{BatchID: uuidOf(b.ID), Attempt: attempt, At: now})
				if merr == nil {
					merr = messageEvents(ctx, q, moved, now)
				}
				if merr == nil {
					merr = q.MarkBatchHandedOff(ctx, store.MarkBatchHandedOffParams{ID: b.ID, Attempt: attempt})
				}
				err = merr
				res.Sent++
			case final:
				moved, merr := q.FailBatchMessages(ctx, store.FailBatchMessagesParams{BatchID: uuidOf(b.ID), ReasonCode: text(string(reason)), Attempt: attempt, At: now})
				if merr == nil {
					merr = messageEvents(ctx, q, moved, now)
				}
				if merr == nil {
					merr = q.MarkBatchFailed(ctx, store.MarkBatchFailedParams{ID: b.ID, Attempt: attempt})
				}
				err = merr
				res.Failed++
			default:
				err = q.CountBatchAttempt(ctx, store.CountBatchAttemptParams{ID: b.ID, Attempt: attempt})
				res.Retrying++
			}
			if err != nil {
				return fmt.Errorf("recording batch %s: %w", b.ID, err)
			}
		}
		return nil
	})
	if err != nil {
		return HandOffResult{}, fmt.Errorf("app: handing off batches: %w", err)
	}
	if env != EnvSandbox {
		s.alertBroker(ctx, res)
	}
	return res, nil
}

func batchItems(msgs []store.ListBatchMessagesRow, sandbox bool) ([]adapters.BatchItem, error) {
	items := make([]adapters.BatchItem, len(msgs))
	for i, m := range msgs {
		c, err := domain.NewCorrelator(m.Correlator)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", adapters.ErrInvalidHandOff, err)
		}
		items[i] = adapters.BatchItem{
			Correlator: c, Recipient: m.Recipient.String, Network: msisdn.Network(m.Network.String),
			Text: m.Text.String, SenderID: m.SenderID, SendAt: m.CreatedAt, Sandbox: sandbox,
		}
	}
	return items, nil
}

func (s *Service) logBatchHandOff(ctx context.Context, q *store.Queries, b store.ClaimHeldBatchesRow, queue string, attempt int32, kind string, cause error) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	var msg string
	if cause != nil {
		msg = cause.Error() // the adapter's errors name correlators and queues, never numbers or text
		if len(msg) > 500 {
			msg = msg[:500]
		}
		s.Logger.WarnContext(ctx, "messaging: batch hand-off failed", "batch_id", b.ID, "tenant_id", b.TenantID,
			"attempt", attempt, "outcome", kind, "error", cause)
	}
	err = q.LogHandoff(ctx, store.LogHandoffParams{
		ID: id, TenantID: b.TenantID, BatchID: uuidOf(b.ID), Queue: queue,
		Attempt: attempt, Outcome: kind, Error: text(msg), At: s.Clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("logging batch %s's hand-off: %w", b.ID, err)
	}
	return nil
}

// SettleBatches captures or releases the holds of campaigns' batches
// whose messages are all final (data model §11): the billable messages'
// tokens as one capture with their count as events, or a release when
// none is billable. A ledger error leaves the batch for the next sweep.
func (s *Service) SettleBatches(ctx context.Context, batch int) (int, error) {
	n := 0
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rows, err := q.ListSettleableBatches(ctx, int32(batch)) //nolint:gosec // a configured batch
		if err != nil {
			return fmt.Errorf("listing batches to settle: %w", err)
		}
		now := s.Clock.Now()
		for _, r := range rows {
			tokens, err := decimal.NewFromString(numericText(r.Tokens))
			if err != nil {
				return fmt.Errorf("batch %s's tokens: %w", r.ID, err)
			}
			ref := adapters.HoldRef{Type: adapters.HoldBatch, ID: r.ID}
			if r.Environment == EnvLive { // a sandbox batch held nothing
				err = s.Ledger.SettleHold(ctx, r.TenantID, ref, tokens, r.Events)
			}
			if err != nil {
				s.Logger.WarnContext(ctx, "messaging: settling a batch's hold; retried by the sweep", "batch_id", r.ID, "tenant_id", r.TenantID, "error", err)
				continue
			}
			if err := q.MarkBatchMessagesSettled(ctx, store.MarkBatchMessagesSettledParams{BatchID: uuidOf(r.ID), At: now}); err != nil {
				return err
			}
			if err := q.MarkBatchSettled(ctx, store.MarkBatchSettledParams{ID: r.ID, At: now}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("app: settling batches: %w", err)
	}
	return n, nil
}

// CompleteCampaigns brings handed-off campaigns' counts up to date, and
// completes those with no message still open. It returns how many it
// completed.
func (s *Service) CompleteCampaigns(ctx context.Context, batch int) (int, error) {
	n := 0
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rows, err := q.ListSendingCampaigns(ctx, int32(batch)) //nolint:gosec // a configured batch
		if err != nil {
			return fmt.Errorf("listing campaigns: %w", err)
		}
		now := s.Clock.Now()
		for _, r := range rows {
			o, err := q.CampaignOutcomes(ctx, uuidOf(r.ID))
			if err != nil {
				return err
			}
			if err := q.RecordCampaignOutcomes(ctx, store.RecordCampaignOutcomesParams{
				ID: r.ID, Delivered: o.Delivered, Failed: o.Failed, Expired: o.Expired, Complete: o.Open == 0, At: now,
			}); err != nil {
				return err
			}
			if o.Open == 0 {
				if err := campaignCompleted(ctx, q, r.ID, now); err != nil {
					return err
				}
				n++
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("app: completing campaigns: %w", err)
	}
	return n, nil
}

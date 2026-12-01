//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
)

func num(t *testing.T, s string) pgtype.Numeric {
	t.Helper()
	var n pgtype.Numeric
	if err := n.Scan(s); err != nil {
		t.Fatal(err)
	}
	return n
}

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }

// TestQueries_RoundTrip: the starter queries in a tenant transaction as
// messaging_app, and the system's across clients.
func TestQueries_RoundTrip(t *testing.T) {
	ctx := context.Background()
	db := newMessagingDB(t)
	tenant := newID()
	var msg store.MessagingMessage

	err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		camp, err := q.CreateCampaign(ctx, store.CreateCampaignParams{
			ID: newID(), TenantID: tenant, Name: "November launch", Status: "draft", AudienceType: "group",
			AudienceID: newID(), SenderID: "VASPRO", Text: pgtype.Text{String: "Karibu", Valid: true},
			Purpose: "promotional", OutsideWindow: "queue", OnShortfall: "cancel", Pace: 60, Encoding: "gsm7", Segments: 1, Environment: "live",
			CreatedBy: pgUUID(newID()),
		})
		if err != nil {
			return err
		}
		batch, err := q.CreateHandoffBatch(ctx, store.CreateHandoffBatchParams{
			ID: newID(), TenantID: tenant, CampaignID: camp.ID, Messages: 2, Tokens: num(t, "2"), Status: "held",
		})
		if err != nil {
			return err
		}
		base := store.CreateMessageParams{
			TenantID: tenant, Recipient: pgtype.Text{String: "+254700000001", Valid: true}, RecipientHash: []byte{1},
			Network: pgtype.Text{String: "SAFARICOM", Valid: true}, SenderID: "VASPRO", Text: pgtype.Text{String: "Karibu", Valid: true},
			Purpose: "transactional", Encoding: "gsm7", Segments: 1, Tokens: num(t, "1"), Status: store.MessagingMessageStatusAccepted,
			ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(48 * time.Hour), Valid: true}, CreatedAt: time.Now(), Environment: "live",
		}
		single := base
		single.ID = newID()
		if msg, err = q.CreateMessage(ctx, single); err != nil {
			return err
		}
		inBatch := base
		inBatch.ID, inBatch.CampaignID, inBatch.BatchID = newID(), pgUUID(camp.ID), pgUUID(batch.ID)
		second, err := q.CreateMessage(ctx, inBatch)
		if err != nil {
			return err
		}
		if msg.Correlator != firstCorrelator || second.Correlator != firstCorrelator+1 {
			t.Errorf("correlators %d, %d", msg.Correlator, second.Correlator)
		}
		got, err := q.GetMessage(ctx, msg.ID)
		if err != nil || got.Correlator != msg.Correlator {
			t.Errorf("GetMessage = %+v, %v", got, err)
		}
		for attempt := int32(1); attempt <= 2; attempt++ {
			if _, err := q.InsertHandoff(ctx, store.InsertHandoffParams{
				ID: newID(), TenantID: tenant, MessageID: pgUUID(msg.ID), Queue: "VASPRO_QUICK_1", Attempt: attempt, Outcome: "unconfirmed",
			}); err != nil {
				return err
			}
		}
		if hs, err := q.ListHandoffsForMessage(ctx, pgUUID(msg.ID)); err != nil || len(hs) != 2 || hs[0].Attempt != 1 {
			t.Errorf("hand-offs = %+v, %v", hs, err)
		}
		set := store.SetLimitParams{
			ID: newID(), TenantID: tenant, Scope: "account", Metric: "messages", Period: "day",
			Value: num(t, "1000"), Hard: true, WarnPercent: 80, UpdatedBy: newID(),
		}
		first, err := q.SetLimit(ctx, set)
		if err != nil {
			return err
		}
		set.ID, set.Value = newID(), num(t, "2000")
		again, err := q.SetLimit(ctx, set)
		if err != nil {
			return err
		}
		if again.ID != first.ID {
			t.Errorf("setting a limit again made a second row")
		}
		if ls, err := q.ListLimits(ctx); err != nil || len(ls) != 1 {
			t.Errorf("limits = %+v, %v", ls, err)
		}
		day := pgtype.Date{Time: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), Valid: true}
		if _, err := q.InsertLimitWarning(ctx, store.InsertLimitWarningParams{TenantID: tenant, LimitID: first.ID, PeriodStart: day, Level: "warning"}); err != nil {
			return err
		}
		if _, err := q.InsertLimitWarning(ctx, store.InsertLimitWarningParams{TenantID: tenant, LimitID: first.ID, PeriodStart: day, Level: "warning"}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a second warning: %v, want ErrNoRows", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("another client sees nothing", func(t *testing.T) {
		err := db.app.WithTenantTx(ctx, newID(), func(ctx context.Context, tx pgx.Tx) error {
			q := store.New(tx)
			if _, err := q.GetMessage(ctx, msg.ID); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("GetMessage: %v", err)
			}
			if ls, err := q.ListLimits(ctx); err != nil || len(ls) != 0 {
				t.Errorf("limits: %v, %v", ls, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the system matches a report by correlator, once", func(t *testing.T) {
		err := db.app.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
			q := store.New(tx)
			m, err := q.GetMessageByCorrelator(ctx, firstCorrelator)
			if err != nil || m.ID != msg.ID {
				t.Errorf("GetMessageByCorrelator = %v, %v", m.ID, err)
			}
			p := store.InsertDeliveryReportParams{
				ID: newID(), TenantID: tenant, MessageID: msg.ID, Source: "kannel_v3", Correlator: firstCorrelator,
				ReportType: 1, Outcome: "delivered", Effect: "delivered", ValueHash: hash32(7), Raw: pgtype.Text{String: "type=1", Valid: true},
			}
			if _, err := q.InsertDeliveryReport(ctx, p); err != nil {
				return err
			}
			p.ID, p.Raw = newID(), pgtype.Text{String: "type=1&again", Valid: true}
			if _, err := q.InsertDeliveryReport(ctx, p); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("a repeated report: %v, want ErrNoRows", err)
			}
			if rs, err := q.ListDeliveryReportsForMessage(ctx, msg.ID); err != nil || len(rs) != 1 || rs[0].Raw.String != "type=1" {
				t.Errorf("reports = %+v, %v", rs, err)
			}
			u := store.InsertUnmatchedReportParams{
				ID: newID(), Source: "kannel_v3", Reason: "legacy", Correlator: pgtype.Text{String: "5470000001", Valid: true},
				ReportType: pgtype.Int4{Int32: 2, Valid: true}, ValueHash: hash32(8),
			}
			if err := q.InsertUnmatchedReport(ctx, u); err != nil {
				return err
			}
			if err := q.InsertUnmatchedReport(ctx, u); err != nil {
				t.Errorf("a repeated unmatched report: %v, want skipped", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("deleting a limit", func(t *testing.T) {
		err := db.app.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
			q := store.New(tx)
			ls, err := q.ListLimits(ctx)
			if err != nil || len(ls) != 1 {
				return errors.Join(err, errors.New("no limit"))
			}
			if n, err := q.DeleteLimit(ctx, ls[0].ID); err != nil || n != 1 {
				t.Errorf("DeleteLimit = %d, %v", n, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

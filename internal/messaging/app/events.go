package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// Events sent to clients (task 7.12, data model §11, OQ-31): one per
// status a message reaches, written to the outbox in the transaction that
// moves it, and never the number or text.

// messageEvent is a message.* event's data.
type messageEvent struct {
	TenantID   uuid.UUID `json:"tenant_id"`
	MessageID  string    `json:"message_id"`
	ClientRef  string    `json:"client_ref,omitempty"`
	CampaignID string    `json:"campaign_id,omitempty"`
	Status     string    `json:"status"`
	ReasonCode string    `json:"reason_code,omitempty"`
	Network    string    `json:"network,omitempty"`
	SenderID   string    `json:"sender_id"`
	Segments   int32     `json:"segments"`
	Tokens     string    `json:"tokens"`
	Billable   *bool     `json:"billable,omitempty"`
	// Environment tells a sandbox credential's messages from live ones
	// (task 7.13).
	Environment string `json:"environment"`
}

// messageEventType is the event a status sends: queued is accepted (it
// waits for the window); every other status is its own.
func messageEventType(s domain.Status) string {
	if s == domain.StatusQueued {
		return "message.accepted"
	}
	return "message." + string(s)
}

// messageEvents writes, in q's transaction, an event for each of the
// messages just moved, at its status now.
func messageEvents(ctx context.Context, q *store.Queries, moved []uuid.UUID, at time.Time) error {
	if len(moved) == 0 {
		return nil
	}
	rows, err := q.MessagesForEvents(ctx, moved)
	if err != nil {
		return fmt.Errorf("reading messages for their events: %w", err)
	}
	out := make([]outboxRow, 0, len(rows))
	for _, r := range rows {
		d := messageEvent{
			TenantID: r.TenantID, MessageID: messageIDPrefix + "_" + r.ID.String(), ClientRef: r.ClientRef.String,
			Status: string(r.Status), ReasonCode: r.ReasonCode.String, Network: r.Network.String, SenderID: r.SenderID,
			Segments: r.Segments, Tokens: numericText(r.Tokens), Environment: r.Environment,
		}
		if r.CampaignID.Valid {
			d.CampaignID = uuid.UUID(r.CampaignID.Bytes).String()
		}
		if r.Billable.Valid && domain.Status(r.Status).Final() {
			d.Billable = &r.Billable.Bool
		}
		row, err := newOutboxRow(messageEventType(domain.Status(r.Status)), r.TenantID, "message", r.ID, at, d)
		if err != nil {
			return err
		}
		out = append(out, row)
	}
	return writeOutbox(ctx, q, out)
}

// messageIDPrefix is a message's public ID prefix, as the API shows it.
const messageIDPrefix = "msg"

// outboxRow is one outbox_events row, as InsertOutboxEvents reads it.
type outboxRow struct {
	ID          uuid.UUID       `json:"id"`
	TenantID    uuid.UUID       `json:"tenant_id"`
	Aggregate   string          `json:"aggregate"`
	AggregateID uuid.UUID       `json:"aggregate_id"`
	EventType   string          `json:"event_type"`
	Payload     json.RawMessage `json:"payload"`
	OccurredAt  time.Time       `json:"occurred_at"`
}

func newOutboxRow(typ string, tenant uuid.UUID, aggregate string, aggregateID uuid.UUID, at time.Time, data any) (outboxRow, error) {
	id, err := ids.New()
	if err != nil {
		return outboxRow{}, err
	}
	env, err := events.New(id, typ, 1, tenant, at, "", data)
	if err != nil {
		return outboxRow{}, err
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return outboxRow{}, err
	}
	return outboxRow{ID: id, TenantID: tenant, Aggregate: aggregate, AggregateID: aggregateID, EventType: typ, Payload: payload, OccurredAt: at}, nil
}

// writeOutbox writes rows in one statement.
func writeOutbox(ctx context.Context, q *store.Queries, rows []outboxRow) error {
	if len(rows) == 0 {
		return nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if err := q.InsertOutboxEvents(ctx, body); err != nil {
		return fmt.Errorf("writing events: %w", err)
	}
	return nil
}

// campaignCompleted writes campaign.completed for a campaign just
// completed.
func campaignCompleted(ctx context.Context, q *store.Queries, id uuid.UUID, at time.Time) error {
	c, err := q.CampaignForEvent(ctx, id)
	if err != nil {
		return fmt.Errorf("reading campaign %s for its event: %w", id, err)
	}
	data := struct {
		TenantID    uuid.UUID `json:"tenant_id"`
		CampaignID  uuid.UUID `json:"campaign_id"`
		Name        string    `json:"name"`
		Environment string    `json:"environment"`
		Planned     *int32    `json:"planned,omitempty"`
		ReasonCode  string    `json:"reason_code,omitempty"`
		Recipients  int32     `json:"recipients"`
		Accepted    int32     `json:"accepted"`
		Rejected    int32     `json:"rejected"`
		Delivered   int32     `json:"delivered"`
		Failed      int32     `json:"failed"`
		Expired     int32     `json:"expired"`
		FinishedAt  time.Time `json:"finished_at"`
	}{
		TenantID: c.TenantID, CampaignID: c.ID, Name: c.Name, Environment: c.Environment, ReasonCode: c.ReasonCode.String, Recipients: c.Recipients,
		Accepted: c.Accepted, Rejected: c.Rejected, Delivered: c.Delivered, Failed: c.Failed, Expired: c.Expired,
		FinishedAt: c.FinishedAt.Time,
	}
	if c.Planned.Valid {
		data.Planned = &c.Planned.Int32
	}
	row, err := newOutboxRow("campaign.completed", c.TenantID, "campaign", c.ID, at, data)
	if err != nil {
		return err
	}
	return writeOutbox(ctx, q, []outboxRow{row})
}

// limitCrossed is messaging_limit.crossed's data.
type limitCrossed struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	Environment string    `json:"environment"` // always live: the sandbox's cap never warns (task 8.2d)
	LimitID     uuid.UUID `json:"limit_id"`
	Scope       string    `json:"scope"`
	ScopeRef    string    `json:"scope_ref,omitempty"`
	Metric      string    `json:"metric"`
	Period      string    `json:"period"`
	Level       string    `json:"level"`
	WarnPercent int       `json:"warn_percent"`
	Value       string    `json:"value"`
	Hard        bool      `json:"hard"`
	PeriodStart string    `json:"period_start"`
}

// recordWarnings stores each warning a send crossed, once per limit,
// level and period, and sends messaging_limit.crossed for each new one,
// in q's transaction.
func recordWarnings(ctx context.Context, q *store.Queries, warns []limitWarning, at time.Time) error {
	var out []outboxRow
	for _, w := range warns {
		_, err := q.InsertLimitWarning(ctx, w.params)
		if isNoRows(err) {
			continue // warned already this period
		}
		if err != nil {
			return err
		}
		l := w.limit
		row, err := newOutboxRow("messaging_limit.crossed", w.params.TenantID, "limit", l.ID, at, limitCrossed{
			TenantID: w.params.TenantID, Environment: EnvLive, LimitID: l.ID, Scope: string(l.Scope), ScopeRef: l.ScopeRef, Metric: string(l.Metric),
			Period: string(l.Period), Level: w.params.Level, WarnPercent: l.WarnPercent, Value: l.Value.String(), Hard: l.Hard,
			PeriodStart: w.params.PeriodStart.Time.Format(time.DateOnly),
		})
		if err != nil {
			return err
		}
		out = append(out, row)
	}
	return writeOutbox(ctx, q, out)
}

// limitWarning is one crossing to record: the row and the limit it's of.
type limitWarning struct {
	params store.InsertLimitWarningParams
	limit  domain.Limit
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/store"
)

// The webhook inspector's API (task 8.4, OQ-41): each row of the log with
// its latest attempt, a change feed the portal polls every few seconds,
// and the log's retention.

// Retention's defaults: an attempt's answer is kept 30 days, a finished
// delivery 90.
const (
	DefaultAttemptBodyRetention = 30 * 24 * time.Hour
	DefaultDeliveryRetention    = 90 * 24 * time.Hour
	retentionBatch              = 1000
)

// AttemptSummary is a delivery's latest attempt, as the log's rows show it.
type AttemptSummary struct {
	Attempt        int
	StartedAt      time.Time
	DurationMs     int
	Outcome        string
	ResponseStatus *int
}

// DeliveryFeed is one poll of the change feed: the deliveries created or
// moved since the cursor, in the order they were written, and the cursor
// to poll with next. More says another page is ready now.
type DeliveryFeed struct {
	Deliveries []Delivery
	Cursor     string
	More       bool
}

// DeliveryChanges answers the log's changes since cursor, which a page of
// the log (DeliveryPage.Changes) or an earlier poll gave (credentials:read).
// The filter is the log's. A delivery may come again in a later poll;
// take the latest.
func (s *Service) DeliveryChanges(ctx context.Context, user, tenant uuid.UUID, f DeliveryFilter, cursor string, limit int) (DeliveryFeed, error) {
	limit, err := s.checkLog(ctx, user, tenant, f, limit)
	if err != nil {
		return DeliveryFeed{}, err
	}
	at, err := decodeChangesCursor(cursor)
	if err != nil {
		return DeliveryFeed{}, err
	}
	params := store.ListDeliveryChangesParams{
		FromXid:    at.from,
		EndpointID: optionalUUID(f.EndpointID), Status: text(f.Status), EventType: text(f.EventType),
		EventID: optionalUUID(f.EventID), Environment: text(f.Environment),
		MaxRows: int32(limit) + 1, //nolint:gosec // G115: at most MaxDeliveryPage
	}
	if at.afterID != uuid.Nil {
		params.AfterXid = pgtype.Int8{Int64: at.afterXid, Valid: true}
		params.AfterID = pgtype.UUID{Bytes: at.afterID, Valid: true}
	}
	var feed DeliveryFeed
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		// The horizon first: everything stamped below it had committed
		// before the rows are read, so the next poll can start there.
		horizon, err := q.ChangesHorizon(ctx)
		if err != nil {
			return err
		}
		if s.feedHook != nil {
			s.feedHook()
		}
		rows, err := q.ListDeliveryChanges(ctx, params)
		if err != nil {
			return err
		}
		next := changesCursor{from: horizon}
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1].WebhooksDelivery
			next = changesCursor{from: at.from, afterXid: last.ChangeXid, afterID: last.ID}
			feed.More = true
		}
		feed.Cursor = next.encode()
		feed.Deliveries = make([]Delivery, len(rows))
		for i, r := range rows {
			feed.Deliveries[i] = toDelivery(r.WebhooksDelivery)
			feed.Deliveries[i].Environment = r.Environment
		}
		return withLastAttempts(ctx, q, feed.Deliveries)
	})
	if err != nil {
		return DeliveryFeed{}, fmt.Errorf("app: reading the log's changes: %w", err)
	}
	return feed, nil
}

// withLastAttempts fills in each delivery's latest attempt.
func withLastAttempts(ctx context.Context, q *store.Queries, ds []Delivery) error {
	if len(ds) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	rows, err := q.LastAttempts(ctx, ids)
	if err != nil {
		return fmt.Errorf("app: reading the latest attempts: %w", err)
	}
	byDelivery := make(map[uuid.UUID]*AttemptSummary, len(rows))
	for _, r := range rows {
		a := &AttemptSummary{Attempt: int(r.Attempt), StartedAt: r.StartedAt, DurationMs: int(r.DurationMs), Outcome: r.Outcome}
		if r.ResponseStatus.Valid {
			v := int(r.ResponseStatus.Int32)
			a.ResponseStatus = &v
		}
		byDelivery[r.DeliveryID] = a
	}
	for i := range ds {
		ds[i].LastAttempt = byDelivery[ds[i].ID]
	}
	return nil
}

// changesCursor is a position in the change feed: every delivery stamped
// from `from` on, after (afterXid, afterID) when a poll stopped mid-way.
type changesCursor struct {
	from     int64
	afterXid int64
	afterID  uuid.UUID
}

const changesCursorPrefix = "c1|"

func (c changesCursor) encode() string {
	s := changesCursorPrefix + strconv.FormatInt(c.from, 10)
	if c.afterID != uuid.Nil {
		s += "|" + strconv.FormatInt(c.afterXid, 10) + "|" + c.afterID.String()
	}
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func decodeChangesCursor(c string) (changesCursor, error) {
	bad := fmt.Errorf("%w: not a changes cursor the log gave", ErrValidation)
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || !strings.HasPrefix(string(raw), changesCursorPrefix) {
		return changesCursor{}, bad
	}
	parts := strings.Split(strings.TrimPrefix(string(raw), changesCursorPrefix), "|")
	if len(parts) != 1 && len(parts) != 3 {
		return changesCursor{}, bad
	}
	var out changesCursor
	if out.from, err = strconv.ParseInt(parts[0], 10, 64); err != nil || out.from < 0 {
		return changesCursor{}, bad
	}
	if len(parts) == 3 {
		if out.afterXid, err = strconv.ParseInt(parts[1], 10, 64); err != nil || out.afterXid < out.from {
			return changesCursor{}, bad
		}
		if out.afterID, err = uuid.Parse(parts[2]); err != nil || out.afterID == uuid.Nil {
			return changesCursor{}, bad
		}
	}
	return out, nil
}

// RetentionResult is what one sweep of the log did.
type RetentionResult struct {
	Trimmed int64 // attempts whose answer was cleared
	Deleted int64 // finished deliveries deleted, with their attempts
}

// SweepDeliveryLog applies the log's retention as webhooks_system, in
// batches until nothing is due: attempts started bodyRetention ago lose
// their answer's body and headers; deliveries finished deliveryRetention
// ago go with their attempts, a replay's original once the replay has.
// Safe to run on every replica at once.
func (s *Service) SweepDeliveryLog(ctx context.Context) (RetentionResult, error) {
	now := s.clk.Now()
	var out RetentionResult
	for {
		n, err := s.systemExecRows(ctx, func(q *store.Queries) (int64, error) {
			return q.TrimAttempts(ctx, store.TrimAttemptsParams{At: now, Cutoff: now.Add(-s.bodyRetention), MaxRows: retentionBatch})
		})
		if err != nil {
			return out, fmt.Errorf("app: trimming attempts: %w", err)
		}
		out.Trimmed += n
		if n < retentionBatch {
			break
		}
	}
	for {
		n, err := s.systemExecRows(ctx, func(q *store.Queries) (int64, error) {
			return q.DeleteFinishedDeliveries(ctx, store.DeleteFinishedDeliveriesParams{Cutoff: now.Add(-s.deliveryRetention), MaxRows: retentionBatch})
		})
		if err != nil {
			return out, fmt.Errorf("app: deleting finished deliveries: %w", err)
		}
		out.Deleted += n
		// A pass that deleted anything may have freed an original whose
		// replay it took; go again until one finds nothing.
		if n == 0 {
			break
		}
	}
	if out.Trimmed > 0 || out.Deleted > 0 {
		s.log.InfoContext(ctx, "webhooks: delivery log swept", "attempts_trimmed", out.Trimmed, "deliveries_deleted", out.Deleted)
	}
	return out, nil
}

func (s *Service) systemExecRows(ctx context.Context, fn func(*store.Queries) (int64, error)) (int64, error) {
	var n int64
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = fn(store.New(tx))
		return err
	})
	return n, err
}

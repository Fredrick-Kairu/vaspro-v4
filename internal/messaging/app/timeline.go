package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
)

// TimelineKind is what a timeline entry records.
type TimelineKind string

const (
	TimelineStatus  TimelineKind = "status"   // a status the message reached
	TimelineHandOff TimelineKind = "handoff"  // an attempt to hand it to the SMS engine
	TimelineReport  TimelineKind = "report"   // a delivery report about it
	TimelineAutoBuy TimelineKind = "auto_buy" // the tokens its hold, or its batch's, bought first (task 8.2b)
)

// TimelineEntry is one thing that happened to a message (task 7.12,
// OQ-31). Only the fields of its kind are set.
type TimelineEntry struct {
	At   time.Time
	Kind TimelineKind
	// status: the status and why.
	Status     domain.Status
	ReasonCode string
	// handoff: the queue (VASPRO_QUICK… or VASPRO_OUTBOX_API for a
	// campaign's batch), the attempt and its outcome. Not the adapter's
	// error text.
	Queue   string
	Attempt int
	Outcome string
	// report: Kannel's type, what it said, stat and err as reported, and
	// what it did (with ReasonCode when it failed the message). Never the
	// raw report: it carries the number.
	ReportType int
	Stat, Err  string
	Effect     string
	// auto_buy: the tokens bought, what they cost in the wallet's
	// currency, and the ledger's purchase.
	Tokens        decimal.Decimal
	CostMinor     int64
	Currency      string
	TransactionID uuid.UUID
}

// rank orders entries at the same instant: the message is accepted
// before it's handed off, handed off before it's sent, and reported on
// before it's final.
func (e TimelineEntry) rank() int {
	switch {
	case e.Kind == TimelineAutoBuy: // the purchase came before the hold, so before acceptance
		return -1
	case e.Kind == TimelineHandOff:
		return 1
	case e.Kind == TimelineReport:
		return 3
	case e.Status == domain.StatusSent:
		return 2
	case e.Status.Final() && e.Status != domain.StatusRejected:
		return 4
	}
	return 0
}

// MessageTimeline is a message's statuses, hand-off attempts and delivery
// reports, oldest first: messaging:read or sms:read in the message's
// account. A campaign message's hand-offs are its batch's.
func (s *Service) MessageTimeline(ctx context.Context, c Caller, tenant, id uuid.UUID) ([]TimelineEntry, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return nil, err
	}
	var (
		msg      store.MessagingMessage
		handoffs []store.MessagingHandoff
		bought   *AutoBuy
	)
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if msg, err = q.GetMessage(ctx, id); err != nil {
			return err
		}
		if handoffs, err = q.ListHandoffsForMessage(ctx, uuidOf(id)); err != nil {
			return err
		}
		batch, err := q.ListBatchHandoffsForMessage(ctx, id)
		if err != nil {
			return err
		}
		handoffs = append(handoffs, batch...)
		bought, err = autoBuyFor(ctx, q, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(msg.Environment)) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("app: reading the message's timeline: %w", err)
	}
	// Reports are messaging_system's alone; the message is the caller's.
	var reports []store.MessagingDeliveryReport
	if err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		reports, err = store.New(tx).ListDeliveryReportsForMessage(ctx, msg.ID)
		return err
	}); err != nil {
		return nil, fmt.Errorf("app: reading the message's reports: %w", err)
	}

	first := domain.Status(msg.Status)
	if first != domain.StatusQueued && first != domain.StatusRejected {
		first = domain.StatusAccepted
	}
	var out []TimelineEntry
	entry := TimelineEntry{At: msg.CreatedAt, Kind: TimelineStatus, Status: first}
	if first == domain.StatusRejected {
		entry.ReasonCode = msg.ReasonCode.String
	}
	out = append(out, entry)
	if msg.SentAt.Valid {
		out = append(out, TimelineEntry{At: msg.SentAt.Time, Kind: TimelineStatus, Status: domain.StatusSent})
	}
	if st := domain.Status(msg.Status); st.Final() && st != domain.StatusRejected {
		out = append(out, TimelineEntry{At: msg.FinalAt.Time, Kind: TimelineStatus, Status: st, ReasonCode: msg.ReasonCode.String})
	}
	if b := bought; b != nil {
		out = append(out, TimelineEntry{At: b.At, Kind: TimelineAutoBuy, Tokens: b.Tokens, CostMinor: b.CostMinor, Currency: b.Currency, TransactionID: b.TransactionID})
	}
	for _, h := range handoffs {
		out = append(out, TimelineEntry{At: h.At, Kind: TimelineHandOff, Queue: h.Queue, Attempt: int(h.Attempt), Outcome: h.Outcome})
	}
	for _, r := range reports {
		out = append(out, TimelineEntry{
			At: r.ReceivedAt, Kind: TimelineReport, ReportType: int(r.ReportType), Outcome: r.Outcome,
			Stat: r.Stat.String, Err: r.Err.String, Effect: r.Effect, ReasonCode: r.ReasonCode.String,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].rank() < out[j].rank()
	})
	return out, nil
}

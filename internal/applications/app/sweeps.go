package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// sweepBatch is how much one pass of a sweep takes.
const sweepBatch = 100

// slaCrossed is application.sla_crossed's data
// (docs/events/application.sla_crossed.schema.json).
type slaCrossed struct {
	TenantID      uuid.UUID  `json:"tenant_id"`
	ApplicationID uuid.UUID  `json:"application_id"`
	TicketID      uuid.UUID  `json:"ticket_id"`
	ItemID        uuid.UUID  `json:"item_id"`
	Network       string     `json:"network"`
	Phase         string     `json:"phase"`
	Level         string     `json:"level"`
	DueAt         time.Time  `json:"due_at"`
	AssigneeID    *uuid.UUID `json:"assignee_id"`
	CrossedAt     time.Time  `json:"crossed_at"`
}

// RunSLA warns about, then escalates, staff's steps past their times
// (the pack's applications.sla, data model §13), once each: found across
// clients, then each timer under its lock in its client's transaction. A
// breach is also an alert line monitoring pages on. A late sweep may warn
// and escalate one timer at once.
func (s *Service) RunSLA(ctx context.Context) (warned, breached int, err error) {
	now := s.Clock.Now().UTC()
	var due []store.ApplicationsSlaTimer
	err = s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		due, err = store.New(tx).ListDueTimers(ctx, store.ListDueTimersParams{Now: now, Max: sweepBatch})
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("app: finding due timers: %w", err)
	}
	for _, d := range due {
		w, b, err := s.crossTimer(ctx, d.TenantID, d.ID, now)
		if err != nil {
			return warned, breached, err
		}
		warned += w
		breached += b
	}
	return warned, breached, nil
}

func (s *Service) crossTimer(ctx context.Context, tenant, timerID uuid.UUID, now time.Time) (warned, breached int, err error) {
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		tm, err := q.GetTimerForUpdate(ctx, timerID)
		if err != nil {
			return fmt.Errorf("app: reading the timer: %w", err)
		}
		if tm.StoppedAt.Valid {
			return nil
		}
		it, err := q.GetItemForUpdate(ctx, tm.ItemID)
		if err != nil {
			return fmt.Errorf("app: reading the item: %w", err)
		}
		t, err := q.GetTicketByApplication(ctx, it.ApplicationID)
		if err != nil {
			return fmt.Errorf("app: reading the ticket: %w", err)
		}
		cross := func(level string) error {
			data := slaCrossed{TenantID: tenant, ApplicationID: it.ApplicationID, TicketID: t.ID, ItemID: it.ID, Network: it.Network,
				Phase: tm.Phase, Level: level, DueAt: tm.BreachAt, CrossedAt: now}
			if t.AssigneeID.Valid {
				who := uuid.UUID(t.AssigneeID.Bytes)
				data.AssigneeID = &who
			}
			env, err := events.New(newID(), "application.sla_crossed", 1, tenant, now, "", data)
			if err != nil {
				return fmt.Errorf("app: building the event: %w", err)
			}
			return outbox.Write(ctx, tx, "application_item", it.ID, env)
		}
		if !tm.WarnedAt.Valid && !now.Before(tm.WarnAt) {
			if _, err := q.MarkTimerWarned(ctx, store.MarkTimerWarnedParams{At: now, ID: tm.ID}); err != nil {
				return fmt.Errorf("app: marking the warning: %w", err)
			}
			if err := cross("warning"); err != nil {
				return err
			}
			warned = 1
		}
		if !tm.BreachedAt.Valid && !now.Before(tm.BreachAt) {
			if _, err := q.MarkTimerBreached(ctx, store.MarkTimerBreachedParams{At: now, ID: tm.ID}); err != nil {
				return fmt.Errorf("app: marking the breach: %w", err)
			}
			if err := cross("breached"); err != nil {
				return err
			}
			breached = 1
			s.Logger.ErrorContext(ctx, "applications: a staff step breached its SLA", "alert", "applications_sla_breached",
				"tenant_id", tenant, "application_id", it.ApplicationID, "network", it.Network, "phase", tm.Phase)
		}
		return nil
	})
	return warned, breached, err
}

// RunSandbox takes the steps of sandbox items that have waited
// SandboxDelay (data model §13): sourcing, made-up options, the client's
// choice of the first, applying, approval and payment, as the system.
func (s *Service) RunSandbox(ctx context.Context) (moved int, err error) {
	now := s.Clock.Now().UTC()
	var due []store.ApplicationsApplicationItem
	err = s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		due, err = store.New(tx).ListSandboxDue(ctx, store.ListSandboxDueParams{Cutoff: now.Add(-s.SandboxDelay), Max: sweepBatch})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("app: finding sandbox steps: %w", err)
	}
	for _, it := range due {
		ok, err := s.sandboxStep(ctx, it, now)
		if err != nil {
			return moved, err
		}
		if ok {
			moved++
		}
	}
	return moved, nil
}

func (s *Service) sandboxStep(ctx context.Context, due store.ApplicationsApplicationItem, now time.Time) (bool, error) {
	stepped := false
	err := s.Pool.WithTenantTx(ctx, due.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, Caller{}, due.ApplicationID)
		if err != nil {
			return err
		}
		i := indexOfNetwork(items, due.Network)
		if i < 0 || items[i].State != due.State || items[i].StateChangedAt.After(now.Add(-s.SandboxDelay)) {
			return nil // moved on since it was found
		}
		ref, err := reference(ctx, q, row.ID)
		if err != nil {
			return err
		}
		m := s.newMover(tx, q, row, items, ref, now)
		if err := m.sandboxStep(ctx, i); err != nil {
			return err
		}
		stepped = true
		return nil
	})
	return stepped, err
}

// sandboxStep is the step a sandbox item takes from where it is.
func (m *mover) sandboxStep(ctx context.Context, i int) error {
	sys := domain.ActorSystem
	kind := domain.Kind(m.app.Kind)
	switch domain.State(m.items[i].State) {
	case domain.StateSubmitted:
		if kind != domain.KindSenderID {
			return m.move(ctx, i, domain.EventStartSourcing, sys, uuid.Nil, nil)
		}
		name := ""
		if m.app.Name.Valid {
			name = m.app.Name.String
		}
		ids, err := m.offer(ctx, i, []OptionInput{{Code: name, Interval: "month", PricesIncludeTax: true}}, uuid.Nil)
		if err != nil {
			return err
		}
		if err := m.choose(ctx, i, ids[0]); err != nil {
			return err
		}
		return m.move(ctx, i, domain.EventStartApplying, sys, uuid.Nil, nil)
	case domain.StateSourcingOptions:
		if _, err := m.offer(ctx, i, sandboxOptions(kind), uuid.Nil); err != nil {
			return err
		}
		return m.move(ctx, i, domain.EventOfferOptions, sys, uuid.Nil, nil)
	case domain.StateClientChoosing:
		opts, err := m.q.ListOptions(ctx, m.items[i].ID)
		if err != nil {
			return fmt.Errorf("app: reading the options: %w", err)
		}
		for _, o := range opts {
			if o.Status == "offered" {
				if err := m.choose(ctx, i, o.ID); err != nil {
					return err
				}
				return m.move(ctx, i, domain.EventChooseOption, sys, uuid.Nil, nil)
			}
		}
		return errors.New("app: a sandbox item is choosing with nothing offered")
	case domain.StateApplying:
		return m.move(ctx, i, domain.EventApprove, sys, uuid.Nil, nil)
	case domain.StateAwaitingPayment:
		return m.activate(ctx, i) // a sandbox application pays without an invoice
	}
	return nil
}

// sandboxOptions are made-up codes a sandbox client chooses from.
func sandboxOptions(kind domain.Kind) []OptionInput {
	codes := []string{"20001", "20002"}
	if kind == domain.KindUSSDCode {
		codes = []string{"*384*001#", "*384*002#"}
	}
	out := make([]OptionInput, len(codes))
	for i, c := range codes {
		out[i] = OptionInput{Code: c, Interval: "month", PricesIncludeTax: true}
	}
	return out
}

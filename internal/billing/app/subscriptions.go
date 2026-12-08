package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// Subscription is a plan or a recurring top-up an account signed up for.
type Subscription struct {
	ID                               uuid.UUID
	Kind, PlanName, Currency, Status string
	PlanID                           *uuid.UUID
	AmountMinor                      int64
	StartedOn, NextBillOn            time.Time
	CancelledAt                      *time.Time
}

// NewSubscription is a plan to subscribe to, or a recurring top-up's
// amount.
type NewSubscription struct {
	Kind        string // plan or recurring_topup
	PlanID      *uuid.UUID
	AmountMinor int64
}

func toSubscription(s store.BillingSubscription, planName, currency string) Subscription {
	out := Subscription{ID: s.ID, Kind: s.Kind, PlanName: planName, Currency: currency, Status: s.Status,
		AmountMinor: s.TopupMinor.Int64, StartedOn: s.StartedOn.Time, NextBillOn: s.NextBillOn.Time}
	if s.PlanID.Valid {
		id := uuid.UUID(s.PlanID.Bytes)
		out.PlanID = &id
	}
	if s.CancelledAt.Valid {
		out.CancelledAt = &s.CancelledAt.Time
	}
	return out
}

// CreateSubscription subscribes the account to a plan version in force
// for its country, billed in advance from today; or sets up a recurring
// top-up, first requested at the next billing day, more than 0 and at
// most the country's API top-up maximum (billing:manage; OQ-49).
func (s *Service) CreateSubscription(ctx context.Context, user, tenant uuid.UUID, in NewSubscription) (Subscription, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return Subscription{}, err
	}
	switch {
	case in.Kind == "plan" && (in.PlanID == nil || in.AmountMinor != 0):
		return Subscription{}, fmt.Errorf("%w: a plan subscription names its plan and no amount", ErrValidation)
	case in.Kind == "recurring_topup" && in.PlanID != nil:
		return Subscription{}, fmt.Errorf("%w: a recurring top-up names no plan", ErrValidation)
	case in.Kind != "plan" && in.Kind != "recurring_topup":
		return Subscription{}, fmt.Errorf("%w: a subscription is a plan or a recurring_topup", ErrValidation)
	}
	id, err := ids.New()
	if err != nil {
		return Subscription{}, err
	}
	var out Subscription
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		profile, err := q.GetBillingProfile(ctx, tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, tenant)
		}
		if err != nil {
			return err
		}
		zone, err := time.LoadLocation(profile.Timezone)
		if err != nil {
			return err
		}
		now := s.clock.Now()
		today := domain.LocalDate(now, zone)
		params := store.CreateSubscriptionParams{ID: id, TenantID: tenant, Kind: in.Kind, StartedOn: pgDate(today), CreatedBy: user}
		planName, currency := "", profile.Currency
		if in.Kind == "plan" {
			p, err := q.GetPlan(ctx, *in.PlanID)
			inForce := err == nil && p.Status == "active" && p.CountryCode == profile.CountryCode && !p.EffectiveFrom.After(now) &&
				(!p.EffectiveTo.Valid || p.EffectiveTo.Time.After(now))
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !inForce {
				return fmt.Errorf("%w: no plan %s in force here", ErrNotFound, *in.PlanID)
			}
			if err != nil {
				return err
			}
			params.PlanID = pgtype.UUID{Bytes: p.ID, Valid: true}
			params.NextBillOn = pgDate(today) // billed in advance from today (OQ-47)
			planName, currency = p.Name, p.Currency
		} else {
			if err := s.checkTopupAmount(profile.CountryCode, in.AmountMinor); err != nil {
				return err
			}
			params.TopupMinor = pgtype.Int8{Int64: in.AmountMinor, Valid: true}
			params.NextBillOn = pgDate(domain.NextCycleStart(today, int(profile.BillingDay)))
		}
		row, err := q.CreateSubscription(ctx, params)
		out = toSubscription(row, planName, currency)
		return err
	})
	return out, err
}

func (s *Service) checkTopupAmount(country string, amount int64) error {
	var most int64
	if p, ok := s.packs[country]; ok && p.APITopups != nil {
		most = p.APITopups.MaxAmountMinor
	}
	err := domain.CheckTopupAmount(amount, most)
	switch {
	case amount > most && most > 0:
		return fmt.Errorf("%w: at most %d", ErrTopupMaximum, most)
	case err != nil:
		return fmt.Errorf("%w: %w", ErrValidation, err)
	}
	return nil
}

// ListSubscriptions is the account's, newest first (billing:read).
func (s *Service) ListSubscriptions(ctx context.Context, user, tenant uuid.UUID) ([]Subscription, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	var out []Subscription
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		profile, err := q.GetBillingProfile(ctx, tenant)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := q.ListSubscriptions(ctx)
		for _, r := range rows {
			currency := profile.Currency
			if r.PlanCurrency.Valid {
				currency = r.PlanCurrency.String
			}
			out = append(out, toSubscription(store.BillingSubscription{ID: r.ID, TenantID: r.TenantID, Kind: r.Kind, PlanID: r.PlanID,
				TopupMinor: r.TopupMinor, Status: r.Status, StartedOn: r.StartedOn, NextBillOn: r.NextBillOn,
				CancelledAt: r.CancelledAt, CreatedBy: r.CreatedBy}, r.PlanName.String, currency))
		}
		return err
	})
	return out, err
}

// CancelSubscription stops a plan or top-up being billed again; a period
// already billed isn't refunded (billing:manage).
func (s *Service) CancelSubscription(ctx context.Context, user, tenant, id uuid.UUID) (Subscription, error) {
	return s.moveSubscription(ctx, user, tenant, id, func(sub store.BillingSubscription, _ store.BillingBillingProfile, now time.Time) (store.SetSubscriptionStatusParams, error) {
		if sub.Status == "cancelled" {
			return store.SetSubscriptionStatusParams{}, ErrSubscriptionState
		}
		return store.SetSubscriptionStatusParams{Status: "cancelled", CancelledAt: pgtype.Timestamptz{Time: now, Valid: true},
			NextBillOn: sub.NextBillOn}, nil
	})
}

// PauseSubscription pauses an active recurring top-up; plans are
// cancelled instead (OQ-49).
func (s *Service) PauseSubscription(ctx context.Context, user, tenant, id uuid.UUID) (Subscription, error) {
	return s.moveSubscription(ctx, user, tenant, id, func(sub store.BillingSubscription, _ store.BillingBillingProfile, _ time.Time) (store.SetSubscriptionStatusParams, error) {
		if sub.Kind != "recurring_topup" || sub.Status != "active" {
			return store.SetSubscriptionStatusParams{}, ErrSubscriptionState
		}
		return store.SetSubscriptionStatusParams{Status: "paused", NextBillOn: sub.NextBillOn}, nil
	})
}

// ResumeSubscription resumes a paused top-up from the next billing day.
func (s *Service) ResumeSubscription(ctx context.Context, user, tenant, id uuid.UUID) (Subscription, error) {
	return s.moveSubscription(ctx, user, tenant, id, func(sub store.BillingSubscription, p store.BillingBillingProfile, now time.Time) (store.SetSubscriptionStatusParams, error) {
		if sub.Status != "paused" {
			return store.SetSubscriptionStatusParams{}, ErrSubscriptionState
		}
		zone, err := time.LoadLocation(p.Timezone)
		if err != nil {
			return store.SetSubscriptionStatusParams{}, err
		}
		next := domain.NextCycleStart(domain.LocalDate(now, zone), int(p.BillingDay))
		return store.SetSubscriptionStatusParams{Status: "active", NextBillOn: pgDate(next)}, nil
	})
}

// moveSubscription locks the subscription in the account's transaction
// and applies one change to it.
func (s *Service) moveSubscription(ctx context.Context, user, tenant, id uuid.UUID,
	change func(store.BillingSubscription, store.BillingBillingProfile, time.Time) (store.SetSubscriptionStatusParams, error)) (Subscription, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return Subscription{}, err
	}
	var out Subscription
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		sub, err := q.GetSubscriptionForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: subscription %s", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		profile, err := q.GetBillingProfile(ctx, tenant)
		if err != nil {
			return err
		}
		params, err := change(sub, profile, s.clock.Now())
		if err != nil {
			return err
		}
		params.ID = id
		row, err := q.SetSubscriptionStatus(ctx, params)
		if err != nil {
			return err
		}
		name, currency := "", profile.Currency
		if row.PlanID.Valid {
			p, err := q.GetPlan(ctx, row.PlanID.Bytes)
			if err != nil {
				return err
			}
			name, currency = p.Name, p.Currency
		}
		out = toSubscription(row, name, currency)
		return nil
	})
	return out, err
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// Plan is one version of a plan.
type Plan struct {
	ID                                uuid.UUID
	Code, Name, CountryCode, Currency string
	Interval, Status                  string
	PriceMinor                        int64
	PricesIncludeTax                  bool
	EffectiveFrom                     time.Time
	EffectiveTo, DecidedAt            *time.Time
	CreatedBy                         uuid.UUID
	DecidedBy                         *uuid.UUID
}

// PlanInput is a plan version as staff enter it; the currency is the
// country's.
type PlanInput struct {
	Code, Name, CountryCode, Interval string
	PriceMinor                        int64
	PricesIncludeTax                  bool
	Includes                          map[string]any
	EffectiveFrom                     time.Time
	EffectiveTo                       *time.Time
}

// PlanFilter narrows staff's list; "" is any.
type PlanFilter struct{ Status, CountryCode string }

func toPlan(p store.BillingPlan) Plan {
	out := Plan{ID: p.ID, Code: p.Code, Name: p.Name, CountryCode: p.CountryCode, Currency: p.Currency, Interval: p.Interval,
		Status: p.Status, PriceMinor: p.PriceMinor, PricesIncludeTax: p.PricesIncludeTax, EffectiveFrom: p.EffectiveFrom,
		CreatedBy: p.CreatedBy}
	if p.EffectiveTo.Valid {
		out.EffectiveTo = &p.EffectiveTo.Time
	}
	if p.DecidedAt.Valid {
		out.DecidedAt = &p.DecidedAt.Time
	}
	if p.DecidedBy.Valid {
		by := uuid.UUID(p.DecidedBy.Bytes)
		out.DecidedBy = &by
	}
	return out
}

// CreatePlan enters a pending plan version (staff; OQ-49). It isn't sold
// until another staff member approves it.
func (s *Service) CreatePlan(ctx context.Context, staff uuid.UUID, in PlanInput) (Plan, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Plan{}, err
	}
	if err := domain.CheckPlan(domain.PlanVersion{Code: in.Code, Name: in.Name, Interval: in.Interval, PriceMinor: in.PriceMinor,
		PricesIncludeTax: in.PricesIncludeTax, Includes: in.Includes, EffectiveFrom: in.EffectiveFrom, EffectiveTo: in.EffectiveTo}); err != nil {
		return Plan{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	pack, ok := s.packs[in.CountryCode]
	if !ok {
		return Plan{}, fmt.Errorf("%w: no pack for %q", ErrValidation, in.CountryCode)
	}
	id, err := ids.New()
	if err != nil {
		return Plan{}, err
	}
	includes, err := json.Marshal(map[string]any{})
	if err != nil {
		return Plan{}, err
	}
	var to pgtype.Timestamptz
	if in.EffectiveTo != nil {
		to = pgtype.Timestamptz{Time: *in.EffectiveTo, Valid: true}
	}
	row, err := store.New(s.pool).CreatePlan(ctx, store.CreatePlanParams{
		ID: id, Code: in.Code, Name: in.Name, CountryCode: in.CountryCode, Currency: pack.Currency.Code, Interval: in.Interval,
		PriceMinor: in.PriceMinor, PricesIncludeTax: in.PricesIncludeTax, Includes: includes, EffectiveFrom: in.EffectiveFrom,
		EffectiveTo: to, CreatedBy: staff, CreatedAt: s.clock.Now(),
	})
	if isUnique(err) {
		return Plan{}, fmt.Errorf("%w: %s already has a version from %s", ErrValidation, in.Code, in.EffectiveFrom.Format(time.RFC3339))
	}
	if err != nil {
		return Plan{}, fmt.Errorf("app: creating plan %s: %w", in.Code, err)
	}
	return toPlan(row), nil
}

// ApprovePlan makes a pending version active: another staff member, with
// a fresh step-up; never overlapping an active version of its code.
func (s *Service) ApprovePlan(ctx context.Context, staff, session, id uuid.UUID) (Plan, error) {
	return s.decidePlan(ctx, staff, session, id, "active")
}

// RejectPlan rejects a pending version, as ApprovePlan's rules.
func (s *Service) RejectPlan(ctx context.Context, staff, session, id uuid.UUID) (Plan, error) {
	return s.decidePlan(ctx, staff, session, id, "rejected")
}

func (s *Service) decidePlan(ctx context.Context, staff, session, id uuid.UUID, status string) (Plan, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Plan{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return Plan{}, err
	}
	var out Plan
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		p, err := q.GetPlanForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: plan %s", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		switch {
		case p.Status != "pending":
			return ErrAlreadyDecided
		case p.CreatedBy == staff:
			return ErrMakerCannotDecide
		}
		row, err := q.DecidePlan(ctx, store.DecidePlanParams{ID: id, Status: status,
			DecidedBy: pgtype.UUID{Bytes: staff, Valid: true}, DecidedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true}})
		if isExclusion(err) {
			return ErrPlanOverlap
		}
		out = toPlan(row)
		return err
	})
	return out, err
}

// EndPlan ends an active version from a date after it starts (staff,
// step-up); existing subscriptions keep it (OQ-49).
func (s *Service) EndPlan(ctx context.Context, staff, session, id uuid.UUID, to time.Time) (Plan, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Plan{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return Plan{}, err
	}
	var out Plan
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		p, err := q.GetPlanForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: plan %s", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		if p.Status != "active" {
			return fmt.Errorf("%w: only an active version is ended", ErrValidation)
		}
		if !to.After(p.EffectiveFrom) {
			return fmt.Errorf("%w: a version ends after it starts", ErrValidation)
		}
		row, err := q.EndPlan(ctx, store.EndPlanParams{ID: id, EffectiveTo: pgtype.Timestamptz{Time: to, Valid: true}})
		out = toPlan(row)
		return err
	})
	return out, err
}

// ListStaffPlans is every version, newest first (staff).
func (s *Service) ListStaffPlans(ctx context.Context, staff uuid.UUID, f PlanFilter) ([]Plan, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return nil, err
	}
	rows, err := store.New(s.pool).ListStaffPlans(ctx, store.ListStaffPlansParams{Status: nonEmpty(f.Status), CountryCode: nonEmpty(f.CountryCode)})
	if err != nil {
		return nil, err
	}
	out := make([]Plan, len(rows))
	for i, r := range rows {
		out[i] = toPlan(r)
	}
	return out, nil
}

// ListPlans is what the account may subscribe to: the active versions in
// force for its country (billing:read).
func (s *Service) ListPlans(ctx context.Context, user, tenant uuid.UUID) ([]Plan, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	var out []Plan
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		p, err := q.GetBillingProfile(ctx, tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, tenant)
		}
		if err != nil {
			return err
		}
		rows, err := q.ListPlansInForce(ctx, store.ListPlansInForceParams{CountryCode: p.CountryCode, At: s.clock.Now()})
		for _, r := range rows {
			out = append(out, toPlan(r))
		}
		return err
	})
	return out, err
}

func nonEmpty(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func isUnique(err error) bool    { return pgCode(err) == "23505" }
func isExclusion(err error) bool { return pgCode(err) == "23P01" }

func pgCode(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

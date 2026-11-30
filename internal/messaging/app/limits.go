package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// Limit is one of an account's own limits (system design §5.1).
type Limit struct {
	ID          uuid.UUID
	Scope       string
	ScopeRef    string
	Metric      string
	Period      string
	Value       decimal.Decimal
	Hard        bool
	WarnPercent int
	UpdatedAt   time.Time
}

// LimitList is the account's limits and VASPRO's caps on its tier.
type LimitList struct {
	Limits   []Limit
	TierCaps []adapters.TierCap
}

// SetLimitRequest sets one limit.
type SetLimitRequest struct {
	Scope       string
	ScopeRef    string
	Metric      string
	Period      string
	Value       string
	Hard        bool
	WarnPercent int // 0 is 80
}

func toLimit(r store.MessagingLimit) Limit {
	v, _ := decimal.NewFromString(numericText(r.Value))
	return Limit{
		ID: r.ID, Scope: r.Scope, ScopeRef: r.ScopeRef.String, Metric: r.Metric, Period: r.Period,
		Value: v, Hard: r.Hard, WarnPercent: int(r.WarnPercent), UpdatedAt: r.UpdatedAt,
	}
}

// loadLimits is the account's limits as the counting rules take them.
func (s *Service) loadLimits(ctx context.Context, tenant uuid.UUID) ([]domain.Limit, error) {
	var rows []store.MessagingLimit
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListLimits(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("app: reading limits: %w", err)
	}
	out := make([]domain.Limit, len(rows))
	for i, r := range rows {
		l := toLimit(r)
		out[i] = domain.Limit{
			ID: l.ID, Scope: domain.LimitScope(l.Scope), ScopeRef: l.ScopeRef, Metric: domain.LimitMetric(l.Metric),
			Period: domain.LimitPeriod(l.Period), Value: l.Value, Hard: l.Hard, WarnPercent: l.WarnPercent,
		}
	}
	return out, nil
}

// manager lets only a dashboard user manage limits (an API client never
// can), with messaging:manage and, to change one, a fresh step-up.
func (s *Service) manager(ctx context.Context, c Caller, tenant uuid.UUID, perm string, stepUp bool) error {
	if c.IsClient() {
		if c.ClientTenant != tenant {
			return ErrNotFound // as for any account it isn't in
		}
		return ErrPermissionDenied
	}
	if err := s.authorize(ctx, c, tenant, perm); err != nil {
		return err
	}
	if !stepUp {
		return nil
	}
	fresh, err := s.Identity.IsStepUpFresh(ctx, c.User, c.Session)
	if err != nil {
		return fmt.Errorf("app: checking step-up: %w", err)
	}
	if !fresh {
		return ErrStepUpRequired
	}
	return nil
}

// ListLimits is the account's own limits and its tier's caps.
func (s *Service) ListLimits(ctx context.Context, c Caller, tenant uuid.UUID) (LimitList, error) {
	if err := s.manager(ctx, c, tenant, PermRead, false); err != nil {
		return LimitList{}, err
	}
	profile, err := s.Accounts.DescribeTenant(ctx, tenant)
	if err != nil {
		return LimitList{}, fmt.Errorf("app: describing the account: %w", err)
	}
	var rows []store.MessagingLimit
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err = store.New(tx).ListLimits(ctx)
		return err
	})
	if err != nil {
		return LimitList{}, fmt.Errorf("app: reading limits: %w", err)
	}
	out := LimitList{TierCaps: profile.TierCaps}
	for _, r := range rows {
		out.Limits = append(out.Limits, toLimit(r))
	}
	return out, nil
}

// SetLimit sets one limit, replacing one with the same scope, metric and
// period; created reports a new one. It takes effect on the next send.
func (s *Service) SetLimit(ctx context.Context, c Caller, tenant uuid.UUID, req SetLimitRequest) (Limit, bool, error) {
	if err := s.manager(ctx, c, tenant, PermManage, true); err != nil {
		return Limit{}, false, err
	}
	value, err := checkLimit(&req)
	if err != nil {
		return Limit{}, false, err
	}
	id, err := ids.New()
	if err != nil {
		return Limit{}, false, err
	}
	var row store.MessagingLimit
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		row, err = store.New(tx).SetLimit(ctx, store.SetLimitParams{
			ID: id, TenantID: tenant, Scope: req.Scope, ScopeRef: text(req.ScopeRef), Metric: req.Metric, Period: req.Period,
			Value: numeric(value), Hard: req.Hard, WarnPercent: int32(req.WarnPercent), UpdatedBy: c.User, //nolint:gosec // 1–99
		})
		return err
	})
	if err != nil {
		return Limit{}, false, fmt.Errorf("app: setting the limit: %w", err)
	}
	return toLimit(row), row.ID == id, nil
}

// DeleteLimit removes one of the account's limits.
func (s *Service) DeleteLimit(ctx context.Context, c Caller, tenant, id uuid.UUID) error {
	if err := s.manager(ctx, c, tenant, PermManage, true); err != nil {
		return err
	}
	var n int64
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = store.New(tx).DeleteLimit(ctx, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("app: removing the limit: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// checkLimit applies data model §11's rules for a limit and the
// counting rules' (whole messages and recipients, tokens to a millionth).
func checkLimit(req *SetLimitRequest) (decimal.Decimal, error) {
	bad := func(format string, args ...any) (decimal.Decimal, error) {
		return decimal.Zero, fmt.Errorf("%w: %s", ErrValidation, fmt.Sprintf(format, args...))
	}
	if req.WarnPercent == 0 {
		req.WarnPercent = 80
	}
	switch {
	case !contains([]string{"account", "api_client", "campaign", "sender_id"}, req.Scope):
		return bad("scope %q", req.Scope)
	case (req.Scope == "account") != (req.ScopeRef == ""):
		return bad("the account's limit names nothing; any other names its API client, campaign or sender ID")
	case !contains([]string{"messages", "recipients", "tokens"}, req.Metric):
		return bad("metric %q", req.Metric)
	case !contains([]string{"day", "month", "campaign"}, req.Period):
		return bad("period %q", req.Period)
	case (req.Period == "campaign") != (req.Scope == "campaign"):
		return bad("only a campaign's limit has the campaign period")
	case req.WarnPercent < 1 || req.WarnPercent > 99:
		return bad("warn_percent is 1 to 99")
	}
	if req.Scope == "api_client" || req.Scope == "campaign" {
		if _, err := uuid.Parse(req.ScopeRef); err != nil {
			return bad("scope_ref must be the %s's ID", req.Scope)
		}
	}
	v, err := decimal.NewFromString(req.Value)
	if err != nil || !v.IsPositive() {
		return bad("value must be a decimal more than 0")
	}
	places := int32(0)
	if req.Metric == "tokens" {
		places = 6
	}
	if !v.Equal(v.Truncate(places)) {
		return bad("value has too many decimal places for %s", req.Metric)
	}
	return v, nil
}

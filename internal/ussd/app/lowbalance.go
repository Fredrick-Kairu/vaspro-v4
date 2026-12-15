package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// sandboxCurrency is the ledger's sandbox money (data model §5).
const sandboxCurrency = "XTS"

// Status is the USSD setup's banner (task 11.7): the USSD wallet's alert
// (the ledger's: none, low_balance or empty), its tokens and low-balance
// level, the last 7 complete days' average daily tokens, and whether a
// USSD auto-buy rule is on, so the dashboard offers one.
type Status struct {
	Alert           string
	TokensAvailable decimal.Decimal
	Level           *decimal.Decimal
	DailyAverage    decimal.Decimal
	LowBalanceDays  int
	AutoBuy         bool
}

// Status answers the account's USSD status (ussd:read).
func (a *Apps) Status(ctx context.Context, c Caller, tenant uuid.UUID) (Status, error) {
	if err := a.authorize(ctx, c, tenant, PermRead, ""); err != nil {
		return Status{}, err
	}
	since, until := domain.LowBalanceWindow(a.Clock.Now(), a.zone())
	var window decimal.Decimal
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		row, err := store.New(tx).SessionsBetween(ctx, store.SessionsBetweenParams{Since: date(since), Until: date(until)})
		if err != nil {
			return err
		}
		window, err = numericDecimal(row.Tokens)
		return err
	})
	if err != nil {
		return Status{}, fmt.Errorf("app: the account's sessions: %w", err)
	}
	currency := a.Pack.Currency.Code
	if c.IsClient() && c.Environment == envSandbox {
		currency = sandboxCurrency // a sandbox client's own wallet
	}
	w, err := a.Ledger.Wallet(ctx, tenant, currency)
	if err != nil {
		return Status{}, fmt.Errorf("app: the USSD wallet: %w", err)
	}
	auto, err := a.Ledger.AutoBuyEnabled(ctx, tenant, currency)
	if err != nil {
		return Status{}, fmt.Errorf("app: the auto-buy rule: %w", err)
	}
	return Status{
		Alert: w.Alert, TokensAvailable: w.TokensAvailable, Level: w.Level, AutoBuy: auto, LowBalanceDays: a.Pack.USSD.LowBalanceDays,
		DailyAverage: window.Div(decimal.NewFromInt(domain.LowBalanceWindowDays)).Round(6),
	}, nil
}

// SetLowBalanceLevels sets each tenant's USSD low-balance level in the
// ledger once a day (task 11.7): N days (the pack's) of its last 7
// complete days' average tokens, 0 when its use has stopped. Run on every
// replica: a tenant already set today is skipped. A ledger that fails
// leaves the tenant for the next run. It answers how many it set.
func (a *Apps) SetLowBalanceLevels(ctx context.Context) (int, error) {
	now := a.Clock.Now()
	since, until := domain.LowBalanceWindow(now, a.zone())
	var tenants []uuid.UUID
	err := a.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenants, err = store.New(tx).LowBalanceTenants(ctx, store.LowBalanceTenantsParams{Since: date(since), Until: date(until)})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("app: the tenants to set: %w", err)
	}
	set := 0
	var errs []error
	for _, tenant := range tenants {
		done, err := a.setLevel(ctx, tenant, since, until, now)
		if err != nil {
			errs = append(errs, err)
			a.log().ErrorContext(ctx, "ussd: setting a low-balance level failed; tried next run", "tenant_id", tenant, "error", err)
		}
		if done {
			set++
		}
	}
	return set, errors.Join(errs...)
}

// setLevel sets one tenant's level for the day until, unless it's set.
func (a *Apps) setLevel(ctx context.Context, tenant uuid.UUID, since, until, now time.Time) (bool, error) {
	var done bool
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		already, err := q.LowBalanceLevelSet(ctx, store.LowBalanceLevelSetParams{TenantID: tenant, Day: date(until)})
		if err != nil || already {
			return err
		}
		row, err := q.SessionsBetween(ctx, store.SessionsBetweenParams{Since: date(since), Until: date(until)})
		if err != nil {
			return err
		}
		tokens, err := numericDecimal(row.Tokens)
		if err != nil {
			return err
		}
		level := domain.LowBalanceLevel(tokens, a.Pack.USSD.LowBalanceDays)
		kept, err := a.Ledger.SetLowBalanceLevel(ctx, tenant, a.Pack.Currency.Code, level)
		if err != nil {
			return fmt.Errorf("app: the ledger's level: %w", err)
		}
		n, err := q.RecordLowBalanceLevel(ctx, store.RecordLowBalanceLevelParams{TenantID: tenant, Day: date(until), LevelTokens: numeric(level.String()), Kept: kept, At: now})
		done = n == 1
		return err
	})
	return done, err
}

// zone is the country's time zone; UTC if the pack's can't be loaded
// (the pack's parser checks it).
func (a *Apps) zone() *time.Location {
	loc, err := time.LoadLocation(a.Pack.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

func date(t time.Time) pgtype.Date { return pgtype.Date{Time: t, Valid: true} }

func numericDecimal(n pgtype.Numeric) (decimal.Decimal, error) {
	v, err := n.Value()
	if err != nil || v == nil {
		return decimal.Zero, err
	}
	s, ok := v.(string)
	if !ok {
		return decimal.Zero, fmt.Errorf("app: a numeric read as %T", v)
	}
	return decimal.NewFromString(s)
}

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

	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/store"
)

// Who set a low-balance level (task 11.7): the system's computed level
// never replaces a client's.
const (
	LevelBySystem = "system"
	LevelByClient = "client"
)

// LevelRequest sets a service wallet's low-balance level; Level 0
// clears it.
type LevelRequest struct {
	TenantID    uuid.UUID
	ServiceCode string
	Currency    string
	Level       decimal.Decimal
	SetBy       string
}

// LevelResult is the level in force after the request; Kept when a
// client's level was kept over a system one.
type LevelResult struct {
	Level decimal.Decimal
	SetBy string
	Kept  bool
	Alert domain.AlertState
}

// SetLowBalanceLevel sets a service wallet's low-balance level (task
// 11.7) and looks at its alert at once, so a level above what's left
// sends wallet.low_balance now. Sandbox wallets have none.
func (s *Service) SetLowBalanceLevel(ctx context.Context, req LevelRequest) (LevelResult, error) {
	key := domain.AccountKey{Type: domain.ServiceWallet, ServiceCode: req.ServiceCode, Currency: req.Currency}
	switch {
	case req.SetBy != LevelBySystem && req.SetBy != LevelByClient:
		return LevelResult{}, fmt.Errorf("%w: a level is set by the system or the client", ErrValidation)
	case domain.IsSandboxCurrency(req.Currency):
		return LevelResult{}, fmt.Errorf("%w: sandbox wallets have no low-balance level", ErrValidation)
	case req.Level.IsNegative():
		return LevelResult{}, fmt.Errorf("%w: a level can't be negative", ErrValidation)
	}
	if err := domain.ValidateAccountKey(key); err != nil {
		return LevelResult{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if !req.Level.IsZero() {
		if _, err := domain.ParseTokens(req.Level.String()); err != nil {
			return LevelResult{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
	}
	var res LevelResult
	err := s.pool.WithTenantTx(ctx, req.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		acct, err := resolveClientAccount(ctx, q, req.TenantID, key)
		if err != nil {
			return err
		}
		if _, err := lockBalances(ctx, q, []uuid.UUID{acct.ID}); err != nil {
			return err
		}
		row, found, err := walletAlert(ctx, q, acct)
		if err != nil {
			return err
		}
		if found && row.LevelSetBy.String == LevelByClient && req.SetBy == LevelBySystem {
			res = LevelResult{Level: toDecimal(row.LevelTokens), SetBy: LevelByClient, Kept: true, Alert: domain.AlertState(row.State)}
			return nil
		}
		row.LevelTokens, row.LevelSetBy, row.LevelSetAt = pgtype.Numeric{}, pgtype.Text{}, pgtype.Timestamptz{}
		if !req.Level.IsZero() {
			row.LevelTokens = toNumeric(req.Level)
			row.LevelSetBy = pgtype.Text{String: req.SetBy, Valid: true}
			row.LevelSetAt = pgtype.Timestamptz{Time: s.clk.Now(), Valid: true}
		}
		state, err := s.saveAlert(ctx, tx, acct, row, domain.AlertLevelSet, true)
		if err != nil {
			return err
		}
		res = LevelResult{Level: req.Level, SetBy: req.SetBy, Alert: state}
		if req.Level.IsZero() {
			res.SetBy = ""
		}
		return nil
	})
	return res, s.guardError(err)
}

// reviewAlert looks at a service wallet's alert after its available
// tokens changed; the caller holds the balance's lock. Other accounts
// have none.
func (s *Service) reviewAlert(ctx context.Context, tx pgx.Tx, acct store.LedgerAccount, cause domain.AlertCause) error {
	if acct.Type != store.LedgerAccountType(domain.ServiceWallet) || !acct.TenantID.Valid {
		return nil
	}
	row, found, err := walletAlert(ctx, store.New(tx), acct)
	if err != nil {
		return err
	}
	_, err = s.saveAlert(ctx, tx, acct, row, cause, found)
	return err
}

// noteEmpty marks a wallet empty after a hold was refused for tokens, in
// its own transaction (the refused one rolled back), so the client hears
// of it.
func (s *Service) noteEmpty(ctx context.Context, req HoldRequest) {
	err := s.pool.WithTenantTx(ctx, req.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		acct, err := resolveClientAccount(ctx, q, req.TenantID, req.Account)
		if err != nil {
			return err
		}
		if _, err := lockBalances(ctx, q, []uuid.UUID{acct.ID}); err != nil {
			return err
		}
		return s.reviewAlert(ctx, tx, acct, domain.AlertRefused)
	})
	if err != nil {
		s.log.ErrorContext(ctx, "ledger: recording an empty wallet failed", "tenant_id", req.TenantID, "error", err)
	}
}

// walletAlert reads the wallet's alert row, or a new one (armed, no
// level) when it has none.
func walletAlert(ctx context.Context, q *store.Queries, acct store.LedgerAccount) (store.LedgerWalletAlert, bool, error) {
	row, err := q.GetWalletAlert(ctx, acct.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.LedgerWalletAlert{AccountID: acct.ID, TenantID: acct.TenantID.Bytes, State: string(domain.AlertNone), LowArmed: true}, false, nil
	}
	return row, err == nil, err
}

// saveAlert applies the cause to the row, writes it (a wallet with no
// level that has never been empty needs no row) and the events it sends.
func (s *Service) saveAlert(ctx context.Context, tx pgx.Tx, acct store.LedgerAccount, row store.LedgerWalletAlert, cause domain.AlertCause, found bool) (domain.AlertState, error) {
	q := store.New(tx)
	available, err := walletAvailable(ctx, q, acct.ID)
	if err != nil {
		return "", err
	}
	now := s.clk.Now()
	next, low, empty := domain.ReviewAlert(alertOf(row), domain.MicroTokens(available), cause, now)
	if !found && next.State == domain.AlertNone && next.Level == 0 {
		return next.State, nil
	}
	row.State, row.LowArmed = string(next.State), next.LowArmed
	row.LastLowAt, row.LastEmptyAt = timestamptz(next.LastLow), timestamptz(next.LastEmpty)
	if err := q.SaveWalletAlert(ctx, store.SaveWalletAlertParams(row)); err != nil {
		return "", fmt.Errorf("app: saving the wallet's alert: %w", err)
	}
	if low {
		if err := writeWalletEvent(ctx, tx, "wallet.low_balance", acct, available, &row.LevelTokens, now); err != nil {
			return "", err
		}
	}
	if empty {
		if err := writeWalletEvent(ctx, tx, "wallet.empty", acct, available, nil, now); err != nil {
			return "", err
		}
	}
	return next.State, nil
}

// walletAvailable is a service wallet's tokens left in its open lots
// less those held.
func walletAvailable(ctx context.Context, q *store.Queries, account uuid.UUID) (decimal.Decimal, error) {
	b, err := q.GetBalance(ctx, account)
	if err != nil {
		return decimal.Zero, err
	}
	lots, err := q.ListOpenLots(ctx, account)
	if err != nil {
		return decimal.Zero, err
	}
	return tokensLeft(domainLots(lots)).Sub(toDecimal(b.HeldTokens)), nil
}

func alertOf(r store.LedgerWalletAlert) domain.Alert {
	a := domain.Alert{State: domain.AlertState(r.State), LowArmed: r.LowArmed}
	if r.LevelTokens.Valid {
		a.Level = domain.MicroTokens(toDecimal(r.LevelTokens))
	}
	if r.LastLowAt.Valid {
		a.LastLow = &r.LastLowAt.Time
	}
	if r.LastEmptyAt.Valid {
		a.LastEmpty = &r.LastEmptyAt.Time
	}
	return a
}

func timestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// writeWalletEvent writes wallet.low_balance or wallet.empty
// (client-facing, docs/events).
func writeWalletEvent(ctx context.Context, tx pgx.Tx, eventType string, acct store.LedgerAccount, available decimal.Decimal, level *pgtype.Numeric, now time.Time) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	tenant := uuid.UUID(acct.TenantID.Bytes)
	data := map[string]any{
		"tenant_id": tenant, "environment": environmentOf(acct.Currency), "account_id": acct.ID,
		"service_code": acct.ServiceCode.String, "currency": acct.Currency,
		"tokens_available": available.String(), "at": now.UTC().Format(time.RFC3339),
	}
	if level != nil {
		data["level_tokens"] = toDecimal(*level).String()
	}
	env, err := platformevents.New(id, eventType, 1, tenant, now, "", data)
	if err != nil {
		return fmt.Errorf("app: building %s: %w", eventType, err)
	}
	return outbox.Write(ctx, tx, "wallet", acct.ID, env)
}

package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/store"
)

// Sandbox wallets (task 8.2b, data model §12, OQ-35/OQ-36): sandbox
// money is XTS. Each month, in the account's zone, its first sandbox
// hold, purchase or balance read tops the XTS main wallet up to the
// country's level from VASPRO's sandbox issuance, and gives the sandbox
// SMS wallet its starting auto-buy rule if it has none. Sandbox tokens
// are bought at the account's own (live currency's) prices.

// The sandbox SMS wallet's starting auto-buy rule (OQ-36).
var (
	sandboxAutoBuyBelow  = decimal.NewFromInt(100)
	sandboxAutoBuyTokens = decimal.NewFromInt(1000)
)

// sandboxAccount is what a sandbox operation needs to know about the
// account: its live currency, whose prices it pays, and its month.
type sandboxAccount struct {
	priceCurrency string
	level         int64
	month         string
	resets        time.Time
}

// describeSandbox asks accounts for the account's country, currency and
// zone; a country with no sandbox file has no sandbox (VAL-4000).
func (s *Service) describeSandbox(ctx context.Context, tenant uuid.UUID) (sandboxAccount, error) {
	if s.accounts == nil {
		return sandboxAccount{}, fmt.Errorf("app: accounts isn't configured")
	}
	p, err := s.accounts.DescribeTenant(ctx, tenant)
	if err != nil {
		return sandboxAccount{}, fmt.Errorf("app: describing the account for its sandbox: %w", err)
	}
	sb, ok := s.sandboxes[p.CountryCode]
	if !ok || sb.MonthlyCreditMinor <= 0 {
		return sandboxAccount{}, fmt.Errorf("%w: %s has no sandbox", ErrValidation, p.CountryCode)
	}
	loc, err := time.LoadLocation(p.TimeZone)
	if err != nil {
		return sandboxAccount{}, fmt.Errorf("app: the account's zone %q: %w", p.TimeZone, err)
	}
	month, resets := domain.SandboxMonth(s.clk.Now(), loc)
	return sandboxAccount{priceCurrency: p.Currency, level: sb.MonthlyCreditMinor, month: month, resets: resets}, nil
}

// creditSandbox gives the account its month's credit and its starting
// rule, once. Two first-of-month requests at once make one posting: both
// lock the sandbox main wallet's balance first, so the second finds the
// month already recorded and carries on (OQ-36).
func (s *Service) creditSandbox(ctx context.Context, tenant uuid.UUID, a sandboxAccount) error {
	issuance := domain.AccountKey{Type: domain.SandboxIssuance, Currency: domain.SandboxCurrency}
	err := s.withSystemAccounts(ctx, []domain.AccountKey{issuance}, func() error {
		return s.creditSandboxInTx(ctx, tenant, a, issuance)
	})
	if uniqueViolationOn(err, transactionsKey) {
		return nil // a concurrent request credited the month first
	}
	return s.guardError(err)
}

func (s *Service) creditSandboxInTx(ctx context.Context, tenant uuid.UUID, a sandboxAccount, issuance domain.AccountKey) error {
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		main, err := resolveClientAccount(ctx, q, tenant, domain.AccountKey{Type: domain.MainWallet, Currency: domain.SandboxCurrency})
		if err != nil {
			return err
		}
		locked, err := lockBalances(ctx, q, []uuid.UUID{main.ID})
		if err != nil {
			return err
		}
		done, err := q.SandboxCreditExists(ctx, store.SandboxCreditExistsParams{TenantID: tenant, Month: a.month})
		if err != nil || done {
			return err
		}
		ruleID, err := ids.New()
		if err != nil {
			return err
		}
		if err := q.CreateAutoBuyRuleIfMissing(ctx, store.CreateAutoBuyRuleIfMissingParams{
			ID: ruleID, TenantID: tenant, ServiceCode: "sms", Currency: domain.SandboxCurrency,
			BelowTokens: toNumeric(sandboxAutoBuyBelow), BuyTokens: toNumeric(sandboxAutoBuyTokens),
		}); err != nil {
			return fmt.Errorf("app: the sandbox's starting auto-buy rule: %w", err)
		}
		amount := domain.SandboxCredit(a.level, locked[main.ID].BalanceMinor)
		credit := store.InsertSandboxCreditParams{TenantID: tenant, Month: a.month, AmountMinor: amount, CreatedAt: s.clk.Now()}
		if amount > 0 {
			posted, err := s.postInTx(ctx, tx, PostRequest{
				TenantID: &tenant, IdempotencyKey: "sandbox-credit:" + a.month, Type: domain.TxnSandboxCredit,
				Description: "sandbox credit for " + a.month,
				Lines: []domain.Line{
					{Account: issuance, Direction: domain.Debit, AmountMinor: amount},
					{Account: domain.AccountKey{Type: domain.MainWallet, Currency: domain.SandboxCurrency}, Direction: domain.Credit, AmountMinor: amount},
				},
			})
			if err != nil {
				return err
			}
			credit.TransactionID = pgUUID(&posted.TransactionID)
		}
		_, err = q.InsertSandboxCredit(ctx, credit)
		return err
	})
}

// prepareSandbox, before a sandbox hold or purchase: the account's
// month credited, and the currency whose prices it pays.
func (s *Service) prepareSandbox(ctx context.Context, tenant uuid.UUID) (string, error) {
	a, err := s.describeSandbox(ctx, tenant)
	if err != nil {
		return "", err
	}
	if err := s.creditSandbox(ctx, tenant, a); err != nil {
		return "", err
	}
	return a.priceCurrency, nil
}

// creditSandboxOnRead is a balance read's top-up: only for an account
// that already has sandbox money, and never failing the read. If it
// can't, the next sandbox hold or purchase does it (OQ-36).
func (s *Service) creditSandboxOnRead(ctx context.Context, tenant uuid.UUID) *time.Time {
	var has bool
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		has, err = store.New(tx).HasSandboxMainWallet(ctx, pgUUID(&tenant))
		return err
	})
	if err != nil || !has {
		return nil
	}
	a, err := s.describeSandbox(ctx, tenant)
	if err != nil {
		s.log.WarnContext(ctx, "ledger: no sandbox top-up on this read; the next sandbox hold does it", "tenant_id", tenant, "error", err)
		return nil
	}
	if err := s.creditSandbox(ctx, tenant, a); err != nil {
		s.log.WarnContext(ctx, "ledger: no sandbox top-up on this read; the next sandbox hold does it", "tenant_id", tenant, "error", err)
	}
	return &a.resets
}

// environmentOf is a client event's environment: sandbox for sandbox
// money (task 8.2d).
func environmentOf(currency string) string {
	if domain.IsSandboxCurrency(currency) {
		return "sandbox"
	}
	return "live"
}

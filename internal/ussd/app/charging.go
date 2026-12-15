package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
)

var (
	// ErrNoFunds: the wallet can't cover the session's hold.
	ErrNoFunds = errors.New("ussd: the wallet can't cover the session")
	// ErrChargingNotEnabled: live sessions can't be charged (a build with
	// no ledger).
	ErrChargingNotEnabled = errors.New("ussd: per-session charging isn't enabled")
	// ErrChargingFailed: the ledger couldn't place the hold within its
	// share of the budget (task 11.7).
	ErrChargingFailed = errors.New("ussd: the session's hold couldn't be placed")
)

// The capture's outcomes in a session's event (task 11.7): the ledger's,
// or none when nothing was held.
const (
	ChargeCaptured     = "captured"
	ChargeCapturedLate = "captured_late"
	ChargeUncollected  = "uncollected"
	ChargeNone         = "none"
)

// HoldFor is how long a session's hold lives (your answer of 15 Dec):
// far longer than any USSD session, so the end's capture lands inside
// it.
const HoldFor = time.Hour

// Charger holds a live session's per-session rate at its start and
// captures it once at its end (task 11.7, data model §14).
type Charger interface {
	// Hold answers the tokens held: ErrNoFunds, ErrChargingNotEnabled or
	// ErrChargingFailed otherwise.
	Hold(ctx context.Context, ls adapters.LiveSession) (decimal.Decimal, error)
	// Capture captures a held session's tokens once (a repeat answers the
	// same), answering the outcome.
	Capture(ctx context.Context, ls adapters.LiveSession) (string, error)
}

// ChargingNotEnabled refuses every live hold, so no live session runs
// uncharged where there's no ledger.
type ChargingNotEnabled struct{}

// Hold implements Charger.
func (ChargingNotEnabled) Hold(context.Context, adapters.LiveSession) (decimal.Decimal, error) {
	return decimal.Zero, ErrChargingNotEnabled
}

// Capture implements Charger: nothing was held.
func (ChargingNotEnabled) Capture(context.Context, adapters.LiveSession) (string, error) {
	return ChargeNone, nil
}

// LedgerCharger charges sessions from the tenant's USSD token wallet.
type LedgerCharger struct {
	Ledger adapters.Ledger
	Pack   *packs.Pack
	Clock  clock.Clock
	// Share bounds the rate and the hold together: a ledger slower than
	// this ends the session charging_failed, within the budget.
	Share   time.Duration
	Metrics Metrics
	Log     *slog.Logger
}

// Hold implements Charger: the network's rate, held from the USSD wallet
// for HoldFor. An empty wallet (or no rate for the network) is
// ErrNoFunds; the ledger unreachable or past its share is
// ErrChargingFailed, logged and counted as a page: each is a client's
// outage.
func (c *LedgerCharger) Hold(ctx context.Context, ls adapters.LiveSession) (decimal.Decimal, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Share)
	defer cancel()
	now := c.Clock.Now()
	rate, err := c.Ledger.RateFor(ctx, ls.TenantID, c.Pack.CountryCode, ls.Network, now)
	if err == nil {
		err = c.Ledger.Hold(ctx, adapters.SessionHold{
			Tenant: ls.TenantID, Session: ls.ID, Currency: c.Pack.Currency.Code, Tokens: rate, ExpiresAt: now.Add(HoldFor),
		})
	}
	switch {
	case err == nil:
		return rate, nil
	case errors.Is(err, adapters.ErrNoTokens), errors.Is(err, adapters.ErrNoRate):
		return decimal.Zero, fmt.Errorf("%w: %w", ErrNoFunds, err)
	}
	c.log().ErrorContext(ctx, "ussd: the ledger couldn't hold a session; it ended charging_failed",
		"alert", "ussd_charging_failed", "severity", "page", "tenant_id", ls.TenantID, "network", ls.Network, "error", err)
	c.Metrics.ChargingFailed(ls.Network)
	return decimal.Zero, fmt.Errorf("%w: %w", ErrChargingFailed, err)
}

// Capture implements Charger. An uncollected charge is logged: the
// ledger keeps it for collection or a write-off.
func (c *LedgerCharger) Capture(ctx context.Context, ls adapters.LiveSession) (string, error) {
	tokens, err := decimal.NewFromString(ls.HoldTokens)
	if err != nil {
		return "", fmt.Errorf("ussd: the session's held tokens %q: %w", ls.HoldTokens, err)
	}
	outcome, err := c.Ledger.Capture(ctx, ls.TenantID, ls.ID, tokens)
	if err != nil {
		return "", fmt.Errorf("ussd: capturing the session's hold: %w", err)
	}
	if outcome != ChargeCaptured {
		c.log().ErrorContext(ctx, "ussd: a session's hold was captured after it expired", "outcome", outcome, "tenant_id", ls.TenantID)
	}
	return outcome, nil
}

func (c *LedgerCharger) log() *slog.Logger {
	if c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

func zero() *big.Int { return big.NewInt(0) }

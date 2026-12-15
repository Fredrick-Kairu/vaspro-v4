package adapters

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
)

// ussdService is the ussd token wallet's service code and rate cards'.
const ussdService = "ussd"

// holdReference is a session's hold's reference type (data model §5).
const holdReference = "ussd_session"

var (
	// ErrNoTokens: the wallet can't cover the hold (the ledger's
	// BAL-4002).
	ErrNoTokens = errors.New("adapters: the USSD wallet can't cover the hold")
	// ErrNoRate: no USSD rate card for the network (the ledger's
	// BAL-4008).
	ErrNoRate = errors.New("adapters: no USSD rate for the network")
)

// Ledger is what ussd asks the ledger (task 11.7): the per-session rate,
// a session's hold and its capture, and the USSD wallet's state.
type Ledger interface {
	// RateFor is the tokens one session on the network uses (ErrNoRate).
	RateFor(ctx context.Context, tenant uuid.UUID, country, network string, at time.Time) (decimal.Decimal, error)
	// Hold reserves a session's tokens, keyed by the session
	// (ErrNoTokens); a repeat is the ledger's replay.
	Hold(ctx context.Context, h SessionHold) error
	// Capture captures a session's hold once; a repeat answers the same
	// outcome: captured, captured_late or uncollected.
	Capture(ctx context.Context, tenant, session uuid.UUID, tokens decimal.Decimal) (string, error)
	// Wallet is the tenant's USSD wallet in a currency; none yet is a
	// zero wallet.
	Wallet(ctx context.Context, tenant uuid.UUID, currency string) (Wallet, error)
	// AutoBuyEnabled answers whether the tenant has an enabled USSD
	// auto-buy rule in the currency.
	AutoBuyEnabled(ctx context.Context, tenant uuid.UUID, currency string) (bool, error)
	// SetLowBalanceLevel sets the USSD wallet's computed low-balance
	// level (0 clears it); kept when a client's level stays instead.
	SetLowBalanceLevel(ctx context.Context, tenant uuid.UUID, currency string, level decimal.Decimal) (kept bool, err error)
}

// SessionHold is one session's hold.
type SessionHold struct {
	Tenant    uuid.UUID
	Session   uuid.UUID
	Currency  string
	Tokens    decimal.Decimal
	ExpiresAt time.Time
}

// Wallet is a USSD wallet as the dashboard's status shows it.
type Wallet struct {
	TokensAvailable decimal.Decimal
	Alert           string // none, low_balance or empty
	Level           *decimal.Decimal
}

// GRPCLedger is Ledger over the ledger's gRPC API.
type GRPCLedger struct {
	client ledgerv1.LedgerServiceClient
	conn   *gogrpc.ClientConn
}

var _ Ledger = (*GRPCLedger)(nil)

// DialLedger connects lazily to the ledger's gRPC API at addr (plaintext
// on the internal network; mTLS is Phase 17); calls fail closed while
// it's down.
func DialLedger(addr string) (*GRPCLedger, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing the ledger at %s: %w", addr, err)
	}
	return &GRPCLedger{client: ledgerv1.NewLedgerServiceClient(conn), conn: conn}, nil
}

// Close closes the connection.
func (l *GRPCLedger) Close() error { return l.conn.Close() }

// RateFor implements Ledger.
func (l *GRPCLedger) RateFor(ctx context.Context, tenant uuid.UUID, country, network string, at time.Time) (decimal.Decimal, error) {
	resp, err := l.client.RateFor(ctx, &ledgerv1.RateForRequest{
		TenantId: tenant.String(), ServiceCode: ussdService, CountryCode: country, OperatorCode: network, AtUnix: at.Unix(),
	})
	if err != nil {
		return decimal.Zero, ledgerError("rate", err)
	}
	rate, err := decimal.NewFromString(resp.GetTokensPerEvent())
	if err != nil {
		return decimal.Zero, fmt.Errorf("adapters: the ledger's rate %q: %w", resp.GetTokensPerEvent(), err)
	}
	return rate, nil
}

// Hold implements Ledger.
func (l *GRPCLedger) Hold(ctx context.Context, h SessionHold) error {
	_, err := l.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
		TenantId:      h.Tenant.String(),
		Account:       &ledgerv1.AccountRef{Type: "service_wallet", ServiceCode: ussdService, Currency: h.Currency},
		ReferenceType: holdReference, ReferenceId: h.Session.String(),
		Tokens: h.Tokens.String(), ExpiresAtUnix: h.ExpiresAt.Unix(),
	})
	return ledgerError("hold", err)
}

// Capture implements Ledger.
func (l *GRPCLedger) Capture(ctx context.Context, tenant, session uuid.UUID, tokens decimal.Decimal) (string, error) {
	resp, err := l.client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
		TenantId: tenant.String(), ReferenceType: holdReference, ReferenceId: session.String(), CapturedTokens: tokens.String(),
	})
	if err != nil {
		return "", ledgerError("capture", err)
	}
	return resp.GetOutcome(), nil
}

// Wallet implements Ledger.
func (l *GRPCLedger) Wallet(ctx context.Context, tenant uuid.UUID, currency string) (Wallet, error) {
	resp, err := l.client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: tenant.String()})
	if err != nil {
		return Wallet{}, ledgerError("balances", err)
	}
	for _, a := range resp.GetAccounts() {
		ref := a.GetAccount()
		if ref.GetType() != "service_wallet" || ref.GetServiceCode() != ussdService || ref.GetCurrency() != currency {
			continue
		}
		w := Wallet{Alert: a.GetAlert()}
		if w.TokensAvailable, err = decimal.NewFromString(a.GetTokensAvailable()); err != nil {
			return Wallet{}, fmt.Errorf("adapters: the ledger's tokens %q: %w", a.GetTokensAvailable(), err)
		}
		if s := a.GetLowBalanceLevel(); s != "" {
			level, err := decimal.NewFromString(s)
			if err != nil {
				return Wallet{}, fmt.Errorf("adapters: the ledger's level %q: %w", s, err)
			}
			w.Level = &level
		}
		return w, nil
	}
	return Wallet{Alert: "none"}, nil
}

// AutoBuyEnabled implements Ledger.
func (l *GRPCLedger) AutoBuyEnabled(ctx context.Context, tenant uuid.UUID, currency string) (bool, error) {
	resp, err := l.client.ListAutoBuyRules(ctx, &ledgerv1.ListAutoBuyRulesRequest{TenantId: tenant.String()})
	if err != nil {
		return false, ledgerError("auto-buy rules", err)
	}
	for _, r := range resp.GetRules() {
		if r.GetServiceCode() == ussdService && r.GetCurrency() == currency && r.GetEnabled() {
			return true, nil
		}
	}
	return false, nil
}

// SetLowBalanceLevel implements Ledger.
func (l *GRPCLedger) SetLowBalanceLevel(ctx context.Context, tenant uuid.UUID, currency string, level decimal.Decimal) (bool, error) {
	resp, err := l.client.SetLowBalanceLevel(ctx, &ledgerv1.SetLowBalanceLevelRequest{
		TenantId: tenant.String(), ServiceCode: ussdService, Currency: currency, LevelTokens: level.String(), SetBy: "system",
	})
	if err != nil {
		return false, ledgerError("low-balance level", err)
	}
	return resp.GetKept(), nil
}

// ledgerError turns the ledger's VASPRO codes (ErrorInfo reasons) into
// this package's errors, keeping the original wrapped.
func ledgerError(what string, err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok {
				switch info.GetReason() {
				case "BAL-4002":
					return fmt.Errorf("%w: %w", ErrNoTokens, err)
				case "BAL-4008":
					return fmt.Errorf("%w: %w", ErrNoRate, err)
				}
			}
		}
	}
	return fmt.Errorf("adapters: ledger %s: %w", what, err)
}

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

// Ledger is what messaging asks the ledger (task 7.6, data model §11):
// the rate, and token holds on the client's SMS wallet.
type Ledger interface {
	RateFor(ctx context.Context, q RateQuery) (decimal.Decimal, error)
	// HoldTokens also returns the purchase the wallet's auto-buy rule
	// made first, if it made one (task 8.2b).
	HoldTokens(ctx context.Context, h TokenHold) (*AutoBuy, error)
	// SettleHold captures tokens for events billable messages, or
	// releases the whole hold when tokens is zero.
	SettleHold(ctx context.Context, tenant uuid.UUID, ref HoldRef, tokens decimal.Decimal, events int64) error
	// AvailableTokens is the SMS wallet's tokens not held, in currency's
	// wallet; zero when the client has none (task 7.11's up-front check).
	AvailableTokens(ctx context.Context, tenant uuid.UUID, currency string) (decimal.Decimal, error)
}

var (
	// ErrNoRate: no rate card in force (the ledger's BAL-4008).
	ErrNoRate = errors.New("ledger: no rate for this service")
	// ErrInsufficientTokens: the SMS wallet can't cover the hold (the
	// ledger's BAL-4002).
	ErrInsufficientTokens = errors.New("ledger: no tokens left for this service")
)

// RateQuery is a rate card lookup; Operator and Variant may be empty.
type RateQuery struct {
	Tenant   uuid.UUID
	Country  string
	Operator string
	Variant  string
	At       time.Time
}

// HoldRef names a hold: one message ("message") or a campaign's hand-off
// batch ("message_batch").
type HoldRef struct {
	Type string
	ID   uuid.UUID
}

const (
	HoldMessage = "message"
	HoldBatch   = "message_batch"
)

// TokenHold reserves tokens on the client's SMS wallet.
type TokenHold struct {
	Tenant    uuid.UUID
	Ref       HoldRef
	Currency  string
	Tokens    decimal.Decimal
	ExpiresAt time.Time
}

// AutoBuy is what a hold's auto-buy bought, in the wallet's currency.
type AutoBuy struct {
	Tokens        decimal.Decimal
	CostMinor     int64
	TransactionID uuid.UUID
}

// smsService is the ledger's service code for SMS tokens.
const smsService = "sms"

// GRPCLedger is Ledger over the ledger's gRPC API.
type GRPCLedger struct {
	client ledgerv1.LedgerServiceClient
	conn   *gogrpc.ClientConn
}

var _ Ledger = (*GRPCLedger)(nil)

// DialLedger connects lazily: messaging starts while the ledger is down.
func DialLedger(addr string) (*GRPCLedger, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing the ledger at %s: %w", addr, err)
	}
	return NewGRPCLedger(conn), nil
}

// NewGRPCLedger uses an existing connection.
func NewGRPCLedger(conn *gogrpc.ClientConn) *GRPCLedger {
	return &GRPCLedger{client: ledgerv1.NewLedgerServiceClient(conn), conn: conn}
}

// Close closes the connection.
func (l *GRPCLedger) Close() error { return l.conn.Close() }

// RateFor implements Ledger.
func (l *GRPCLedger) RateFor(ctx context.Context, q RateQuery) (decimal.Decimal, error) {
	resp, err := l.client.RateFor(ctx, &ledgerv1.RateForRequest{
		TenantId: q.Tenant.String(), ServiceCode: smsService, CountryCode: q.Country,
		OperatorCode: q.Operator, Variant: q.Variant, AtUnix: q.At.Unix(),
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

// HoldTokens implements Ledger. A repeat of the same hold is the
// ledger's replay.
func (l *GRPCLedger) HoldTokens(ctx context.Context, h TokenHold) (*AutoBuy, error) {
	resp, err := l.client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
		TenantId:      h.Tenant.String(),
		Account:       &ledgerv1.AccountRef{Type: "service_wallet", ServiceCode: smsService, Currency: h.Currency},
		ReferenceType: h.Ref.Type, ReferenceId: h.Ref.ID.String(),
		Tokens: h.Tokens.String(), ExpiresAtUnix: h.ExpiresAt.Unix(),
	})
	if err != nil {
		return nil, ledgerError("hold", err)
	}
	b := resp.GetAutoBuy()
	if b == nil {
		return nil, nil
	}
	tokens, err := decimal.NewFromString(b.GetTokens())
	if err != nil {
		return nil, fmt.Errorf("adapters: the ledger's auto-buy tokens %q: %w", b.GetTokens(), err)
	}
	txn, err := uuid.Parse(b.GetTransactionId())
	if err != nil {
		return nil, fmt.Errorf("adapters: the ledger's auto-buy transaction: %w", err)
	}
	return &AutoBuy{Tokens: tokens, CostMinor: b.GetCostMinor(), TransactionID: txn}, nil
}

// SettleHold implements Ledger.
func (l *GRPCLedger) SettleHold(ctx context.Context, tenant uuid.UUID, ref HoldRef, tokens decimal.Decimal, events int64) error {
	if tokens.IsZero() {
		_, err := l.client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{TenantId: tenant.String(), ReferenceType: ref.Type, ReferenceId: ref.ID.String()})
		return ledgerError("release", err)
	}
	_, err := l.client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{
		TenantId: tenant.String(), ReferenceType: ref.Type, ReferenceId: ref.ID.String(),
		CapturedTokens: tokens.String(), Events: events,
	})
	return ledgerError("capture", err)
}

// AvailableTokens implements Ledger.
func (l *GRPCLedger) AvailableTokens(ctx context.Context, tenant uuid.UUID, currency string) (decimal.Decimal, error) {
	resp, err := l.client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: tenant.String()})
	if err != nil {
		return decimal.Zero, ledgerError("balances", err)
	}
	for _, a := range resp.GetAccounts() {
		ref := a.GetAccount()
		if ref.GetType() != "service_wallet" || ref.GetServiceCode() != smsService || ref.GetCurrency() != currency {
			continue
		}
		v, err := decimal.NewFromString(a.GetTokensAvailable())
		if err != nil {
			return decimal.Zero, fmt.Errorf("adapters: the ledger's tokens %q: %w", a.GetTokensAvailable(), err)
		}
		return v, nil
	}
	return decimal.Zero, nil
}

// ledgerError turns the ledger's VASPRO codes (ErrorInfo reasons) into
// this package's errors, keeping the original wrapped.
func ledgerError(what string, err error) error {
	if err == nil {
		return nil
	}
	switch reasonOf(err) {
	case "BAL-4008":
		return fmt.Errorf("%w: %w", ErrNoRate, err)
	case "BAL-4002":
		return fmt.Errorf("%w: %w", ErrInsufficientTokens, err)
	}
	return fmt.Errorf("adapters: ledger %s: %w", what, err)
}

func reasonOf(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return ""
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

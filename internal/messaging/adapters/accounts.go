package adapters

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	accountsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/accounts/v1"
)

// Accounts is what messaging asks accounts (task 7.4): an account's
// country, zone, tier, services and VASPRO's caps, for every send, an API
// client's included (no user).
type Accounts interface {
	DescribeTenant(ctx context.Context, tenant uuid.UUID) (TenantProfile, error)
}

// ErrUnknownTenant is an account accounts doesn't know.
var ErrUnknownTenant = errors.New("accounts: no such account")

// ErrNoTenantAccess is a dashboard user who may not work in the account:
// not a member, or no such account, alike (VAL-4003).
var ErrNoTenantAccess = errors.New("accounts: no access to this account")

// ErrPermissionDenied is a member whose role doesn't allow the
// permission (AUTH-4024).
var ErrPermissionDenied = errors.New("accounts: the role doesn't allow this")

// Access asks whether a dashboard user may do something in an account
// (messaging:send, :read or :manage; task 7.2), on every call, so a
// removed member loses access at once. API clients' scopes are the
// gateway's to check.
type Access interface {
	CheckAccess(ctx context.Context, user, tenant uuid.UUID, permission string) error
}

var _ Access = (*GRPCAccounts)(nil)

// CheckAccess implements Access: NOT_FOUND is ErrNoTenantAccess,
// PERMISSION_DENIED ErrPermissionDenied, and anything else an error, so a
// caller fails closed.
func (a *GRPCAccounts) CheckAccess(ctx context.Context, user, tenant uuid.UUID, permission string) error {
	_, err := a.client.CheckTenantAccess(ctx, &accountsv1.CheckTenantAccessRequest{
		UserId: user.String(), TenantId: tenant.String(), Permission: permission,
	})
	switch status.Code(err) {
	case codes.OK:
		return nil
	case codes.NotFound:
		return ErrNoTenantAccess
	case codes.PermissionDenied:
		return ErrPermissionDenied
	}
	return fmt.Errorf("adapters: checking account access: %w", err)
}

// TenantProfile is accounts' DescribeTenant answer.
type TenantProfile struct {
	CountryCode string
	Currency    string
	Timezone    string
	Status      string
	Tier        string
	Services    map[string]string // service code → selected, enabled, suspended
	TierCaps    []TierCap
}

// TierCap is one of VASPRO's caps on the account's tier.
type TierCap struct {
	Metric string
	Period string
	Value  int64
}

// SMSEnabled reports an active account whose SMS service is enabled: live
// sending needs both (KYC-4020 otherwise).
func (p TenantProfile) SMSEnabled() bool {
	return p.Status == "active" && p.Services["sms"] == "enabled"
}

// GRPCAccounts is Accounts over accounts' gRPC API.
type GRPCAccounts struct {
	client accountsv1.AccountsServiceClient
	conn   *gogrpc.ClientConn
}

var _ Accounts = (*GRPCAccounts)(nil)

// DialAccounts connects lazily.
func DialAccounts(addr string) (*GRPCAccounts, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing accounts at %s: %w", addr, err)
	}
	return NewGRPCAccounts(conn), nil
}

// NewGRPCAccounts uses an existing connection.
func NewGRPCAccounts(conn *gogrpc.ClientConn) *GRPCAccounts {
	return &GRPCAccounts{client: accountsv1.NewAccountsServiceClient(conn), conn: conn}
}

// Close closes the connection.
func (a *GRPCAccounts) Close() error { return a.conn.Close() }

// DescribeTenant implements Accounts.
func (a *GRPCAccounts) DescribeTenant(ctx context.Context, tenant uuid.UUID) (TenantProfile, error) {
	resp, err := a.client.DescribeTenant(ctx, &accountsv1.DescribeTenantRequest{TenantId: tenant.String()})
	if status.Code(err) == codes.NotFound {
		return TenantProfile{}, fmt.Errorf("%w: %w", ErrUnknownTenant, err)
	}
	if err != nil {
		return TenantProfile{}, fmt.Errorf("adapters: describing the account: %w", err)
	}
	p := TenantProfile{
		CountryCode: resp.GetCountryCode(), Currency: resp.GetCurrency(), Timezone: resp.GetTimezone(),
		Status: resp.GetStatus(), Tier: resp.GetTier(), Services: resp.GetServices(),
	}
	for _, c := range resp.GetTierCaps() {
		p.TierCaps = append(p.TierCaps, TierCap{Metric: c.GetMetric(), Period: c.GetPeriod(), Value: c.GetValue()})
	}
	return p, nil
}

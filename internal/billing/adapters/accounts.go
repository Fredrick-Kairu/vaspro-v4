// Package adapters holds billing's outbound integrations behind
// interfaces (.claude/rules/go.md); fakes live in tools/fakes.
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

var (
	// ErrNoTenantAccess: the user may not work in the account, or there's
	// no such account, alike.
	ErrNoTenantAccess = errors.New("adapters: no access to this account")
	// ErrPermissionDenied: the user's role doesn't allow the permission.
	ErrPermissionDenied = errors.New("adapters: the role doesn't allow this")
	// ErrNoTenant: no such account (DescribeTenant).
	ErrNoTenant = errors.New("adapters: no such account")
)

// Accounts is what billing asks accounts: whether a dashboard user may
// work in an account with a permission, asked on every call so a
// removed member loses access at once; and an account's details for its
// billing profile, asked with no user (task 9.2).
type Accounts interface {
	CheckTenantAccess(ctx context.Context, userID, tenantID uuid.UUID, permission string) error
	DescribeTenant(ctx context.Context, tenantID uuid.UUID) (Tenant, error)
	// TenantAdmins are the account's active Admins (task 11.7, for wallet
	// alert emails); an unknown account is ErrNoTenant.
	TenantAdmins(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error)
}

// Tenant is what billing needs to know about an account.
type Tenant struct {
	CountryCode  string
	Currency     string
	Timezone     string
	BillingEmail string // "" when none was given
}

// GRPCAccounts is Accounts over accounts' gRPC API.
type GRPCAccounts struct {
	client accountsv1.AccountsServiceClient
	conn   *gogrpc.ClientConn
}

// DialAccounts connects lazily to accounts' gRPC API at addr (plaintext
// on the internal network; mTLS is Phase 17), so billing starts while
// accounts is down; calls then fail closed.
func DialAccounts(addr string) (*GRPCAccounts, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing accounts at %s: %w", addr, err)
	}
	return &GRPCAccounts{client: accountsv1.NewAccountsServiceClient(conn), conn: conn}, nil
}

// CheckTenantAccess returns ErrNoTenantAccess for NOT_FOUND,
// ErrPermissionDenied for PERMISSION_DENIED, and wraps every other
// failure, so a caller fails closed either way.
func (a *GRPCAccounts) CheckTenantAccess(ctx context.Context, userID, tenantID uuid.UUID, permission string) error {
	_, err := a.client.CheckTenantAccess(ctx, &accountsv1.CheckTenantAccessRequest{
		UserId: userID.String(), TenantId: tenantID.String(), Permission: permission,
	})
	switch status.Code(err) {
	case codes.NotFound:
		return ErrNoTenantAccess
	case codes.PermissionDenied:
		return ErrPermissionDenied
	}
	if err != nil {
		return fmt.Errorf("adapters: checking account access: %w", err)
	}
	return nil
}

// DescribeTenant returns ErrNoTenant for NOT_FOUND and wraps every other
// failure.
func (a *GRPCAccounts) DescribeTenant(ctx context.Context, tenantID uuid.UUID) (Tenant, error) {
	resp, err := a.client.DescribeTenant(ctx, &accountsv1.DescribeTenantRequest{TenantId: tenantID.String()})
	if status.Code(err) == codes.NotFound {
		return Tenant{}, ErrNoTenant
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("adapters: describing the account: %w", err)
	}
	return Tenant{CountryCode: resp.GetCountryCode(), Currency: resp.GetCurrency(), Timezone: resp.GetTimezone(),
		BillingEmail: resp.GetBillingEmail()}, nil
}

// TenantAdmins returns ErrNoTenant for NOT_FOUND and wraps every other
// failure.
func (a *GRPCAccounts) TenantAdmins(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error) {
	resp, err := a.client.ListTenantAdmins(ctx, &accountsv1.ListTenantAdminsRequest{TenantId: tenantID.String()})
	if status.Code(err) == codes.NotFound {
		return nil, ErrNoTenant
	}
	if err != nil {
		return nil, fmt.Errorf("adapters: listing the account's admins: %w", err)
	}
	out := make([]uuid.UUID, 0, len(resp.GetUserIds()))
	for _, s := range resp.GetUserIds() {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("adapters: accounts answered an admin %q: %w", s, err)
		}
		out = append(out, id)
	}
	return out, nil
}

// Close closes the connection.
func (a *GRPCAccounts) Close() error { return a.conn.Close() }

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
)

// Accounts is what ussd asks accounts (task 11.4): whether a dashboard
// user may work in an account with a permission, asked on every call so
// a removed member loses access at once.
type Accounts interface {
	CheckTenantAccess(ctx context.Context, userID, tenantID uuid.UUID, permission string) error
}

// GRPCAccounts is Accounts over accounts' gRPC API.
type GRPCAccounts struct {
	client accountsv1.AccountsServiceClient
	conn   *gogrpc.ClientConn
}

var _ Accounts = (*GRPCAccounts)(nil)

// DialAccounts connects lazily to accounts' gRPC API at addr (plaintext
// on the internal network; mTLS is Phase 17), so ussd starts while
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

// Close closes the connection.
func (a *GRPCAccounts) Close() error { return a.conn.Close() }

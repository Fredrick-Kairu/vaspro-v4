// Package adapters holds applications' outbound integrations behind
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

// Accounts is what applications asks accounts (task 10.2): whether a
// dashboard user may work in an account with a permission, asked on
// every call so a removed member loses access at once; an account's
// country, currency, status and tier, with no user (an API client's
// call has none); and which of the named documents are the account's.
type Accounts interface {
	CheckTenantAccess(ctx context.Context, userID, tenantID uuid.UUID, permission string) error
	DescribeTenant(ctx context.Context, tenantID uuid.UUID) (Tenant, error)
	ListDocuments(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]Document, error)
}

// Tenant is what applications needs to know about an account.
type Tenant struct {
	CountryCode string
	Currency    string
	Status      string // active, suspended or archived
	Tier        string // sandbox, starter, business, financial
	// BillingEmail is the account's billing email, "" when none was given:
	// the notification email's recipient when the application's creator
	// has none (task 10.6).
	BillingEmail string
}

// Document is one of the account's documents: its type and status, never
// its content.
type Document struct {
	ID     uuid.UUID
	Type   string
	Status string // received, accepted, rejected or expired
}

// GRPCAccounts is Accounts over accounts' gRPC API.
type GRPCAccounts struct {
	client accountsv1.AccountsServiceClient
	conn   *gogrpc.ClientConn
}

// DialAccounts connects lazily to accounts' gRPC API at addr (plaintext
// on the internal network; mTLS is Phase 17), so applications starts
// while accounts is down; calls then fail closed.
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
	return Tenant{CountryCode: resp.GetCountryCode(), Currency: resp.GetCurrency(), Status: resp.GetStatus(), Tier: resp.GetTier(),
		BillingEmail: resp.GetBillingEmail()}, nil
}

// ListDocuments returns which of ids are the account's documents.
func (a *GRPCAccounts) ListDocuments(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]Document, error) {
	req := &accountsv1.ListDocumentsRequest{TenantId: tenantID.String()}
	for _, id := range ids {
		req.DocumentIds = append(req.DocumentIds, id.String())
	}
	resp, err := a.client.ListDocuments(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("adapters: listing the account's documents: %w", err)
	}
	docs := make([]Document, 0, len(resp.GetDocuments()))
	for _, d := range resp.GetDocuments() {
		id, err := uuid.Parse(d.GetId())
		if err != nil {
			return nil, fmt.Errorf("adapters: accounts answered a document ID that isn't one: %w", err)
		}
		docs = append(docs, Document{ID: id, Type: d.GetType(), Status: d.GetStatus()})
	}
	return docs, nil
}

// Close closes the connection.
func (a *GRPCAccounts) Close() error { return a.conn.Close() }

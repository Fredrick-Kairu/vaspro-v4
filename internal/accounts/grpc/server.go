// Package grpc serves accounts' internal gRPC API (proto/accounts/v1)
// to other VASPRO services. Never exposed to clients.
package grpc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
	accountsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/accounts/v1"
)

// AccessChecker is the use case this API exposes:
// app.Service.CheckAccess, the same rule accounts' own routes apply.
type AccessChecker interface {
	CheckAccess(ctx context.Context, userID, tenantID uuid.UUID, permission string) (app.TenantAccess, error)
	// DescribeTenant answers with no user (task 7.4).
	DescribeTenant(ctx context.Context, tenantID uuid.UUID) (app.TenantProfile, error)
	// CheckGoLive answers the go-live checklist with no user (task 8.5).
	CheckGoLive(ctx context.Context, tenantID uuid.UUID) (domain.GoLiveChecklist, error)
	// DocumentsByID answers with no user (task 10.2).
	DocumentsByID(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]app.Document, error)
	// TenantAdmins answers with no user (task 11.7).
	TenantAdmins(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error)
}

// ListTenantAdmins implements accountsv1.AccountsServiceServer (task 11.7).
func (s *Server) ListTenantAdmins(ctx context.Context, req *accountsv1.ListTenantAdminsRequest) (*accountsv1.ListTenantAdminsResponse, error) {
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	admins, err := s.access.TenantAdmins(ctx, tenantID)
	switch {
	case err == nil:
	case errors.Is(err, app.ErrNotFound):
		return nil, status.Error(codes.NotFound, "no such account")
	default:
		return nil, status.Error(codes.Internal, "listing the account's admins failed")
	}
	out := &accountsv1.ListTenantAdminsResponse{UserIds: make([]string, len(admins))}
	for i, a := range admins {
		out.UserIds[i] = a.String()
	}
	return out, nil
}

// maxDocumentIDs caps one ListDocuments call.
const maxDocumentIDs = 50

// ListDocuments implements accountsv1.AccountsServiceServer (task 10.2).
func (s *Server) ListDocuments(ctx context.Context, req *accountsv1.ListDocumentsRequest) (*accountsv1.ListDocumentsResponse, error) {
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	if len(req.GetDocumentIds()) > maxDocumentIDs {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d document IDs", maxDocumentIDs)
	}
	ids := make([]uuid.UUID, len(req.GetDocumentIds()))
	for i, raw := range req.GetDocumentIds() {
		if ids[i], err = uuid.Parse(raw); err != nil {
			return nil, status.Error(codes.InvalidArgument, "document_ids must be UUIDs")
		}
	}
	docs, err := s.access.DocumentsByID(ctx, tenantID, ids)
	if err != nil {
		return nil, status.Error(codes.Internal, "listing the documents failed")
	}
	out := &accountsv1.ListDocumentsResponse{}
	for _, d := range docs {
		out.Documents = append(out.Documents, &accountsv1.Document{Id: d.ID.String(), Type: d.Type, Status: d.Status})
	}
	return out, nil
}

// CheckGoLive implements accountsv1.AccountsServiceServer (task 8.5).
func (s *Server) CheckGoLive(ctx context.Context, req *accountsv1.CheckGoLiveRequest) (*accountsv1.CheckGoLiveResponse, error) {
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	c, err := s.access.CheckGoLive(ctx, tenantID)
	switch {
	case err == nil:
	case errors.Is(err, app.ErrNotFound):
		return nil, status.Error(codes.NotFound, "no such account")
	default:
		return nil, status.Error(codes.Unavailable, "the go-live checklist can't be worked out now")
	}
	return &accountsv1.CheckGoLiveResponse{Complete: c.Complete(), Missing: c.Missing()}, nil
}

// DescribeTenant implements accountsv1.AccountsServiceServer (task 7.4).
func (s *Server) DescribeTenant(ctx context.Context, req *accountsv1.DescribeTenantRequest) (*accountsv1.DescribeTenantResponse, error) {
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	p, err := s.access.DescribeTenant(ctx, tenantID)
	switch {
	case err == nil:
	case errors.Is(err, app.ErrNotFound):
		return nil, status.Error(codes.NotFound, "no such account")
	default:
		return nil, status.Error(codes.Internal, "describing the account failed")
	}
	out := &accountsv1.DescribeTenantResponse{
		CountryCode: p.CountryCode, Currency: p.Currency, Timezone: p.Timezone,
		Status: p.Status, Tier: string(p.Tier), Services: p.Services, BillingEmail: p.BillingEmail,
	}
	for _, c := range p.TierCaps {
		out.TierCaps = append(out.TierCaps, &accountsv1.TierCap{Metric: c.Metric, Period: c.Period, Value: c.Value})
	}
	return out, nil
}

// Server implements accountsv1.AccountsServiceServer.
type Server struct {
	accountsv1.UnimplementedAccountsServiceServer
	access AccessChecker
}

// Register adds accounts' gRPC service to s.
func Register(s *gogrpc.Server, access AccessChecker) {
	accountsv1.RegisterAccountsServiceServer(s, &Server{access: access})
}

// CheckTenantAccess implements accountsv1.AccountsServiceServer: OK when
// the user may work in the account (and their role allows the
// permission, if one is asked); no access and no such account are
// NOT_FOUND alike; a role without the permission is PERMISSION_DENIED;
// a permission outside the catalogue is INVALID_ARGUMENT; anything else
// is INTERNAL with no detail.
func (s *Server) CheckTenantAccess(ctx context.Context, req *accountsv1.CheckTenantAccessRequest) (*accountsv1.CheckTenantAccessResponse, error) {
	userID, err := uuid.Parse(req.GetUserId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_id must be a UUID")
	}
	tenantID, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	access, err := s.access.CheckAccess(ctx, userID, tenantID, req.GetPermission())
	switch {
	case err == nil:
	case errors.Is(err, app.ErrNotFound):
		return nil, status.Error(codes.NotFound, "no access to this account")
	case errors.Is(err, domain.ErrPermissionDenied):
		return nil, status.Error(codes.PermissionDenied, "the role doesn't allow this")
	case errors.Is(err, app.ErrUnknownPermission):
		return nil, status.Error(codes.InvalidArgument, "unknown permission")
	default:
		return nil, status.Error(codes.Internal, "checking access failed")
	}
	return &accountsv1.CheckTenantAccessResponse{CountryCode: access.CountryCode, Currency: access.Currency}, nil
}

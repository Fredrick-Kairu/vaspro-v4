// Package grpc serves billing's internal API (proto/billing/v1, task
// 9.7-2) to other VASPRO services, payments' Pay now page first. Never
// exposed to clients.
package grpc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
)

// Server implements billingv1.BillingServiceServer over app.Service.
type Server struct {
	billingv1.UnimplementedBillingServiceServer
	svc *app.Service
	log *slog.Logger
}

// Register adds billing's gRPC service to s. log may be nil.
func Register(s *gogrpc.Server, svc *app.Service, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	billingv1.RegisterBillingServiceServer(s, &Server{svc: svc, log: log})
}

var states = map[string]billingv1.PayLinkState{
	"live": billingv1.PayLinkState_PAY_LINK_STATE_LIVE, "unknown": billingv1.PayLinkState_PAY_LINK_STATE_UNKNOWN,
	"paid": billingv1.PayLinkState_PAY_LINK_STATE_PAID, "void": billingv1.PayLinkState_PAY_LINK_STATE_VOID,
	"expired": billingv1.PayLinkState_PAY_LINK_STATE_EXPIRED, "revoked": billingv1.PayLinkState_PAY_LINK_STATE_REVOKED,
}

// ResolvePayLink implements billingv1.BillingServiceServer. The token is
// never logged.
func (s *Server) ResolvePayLink(ctx context.Context, req *billingv1.ResolvePayLinkRequest) (*billingv1.ResolvePayLinkResponse, error) {
	got, err := s.svc.ResolvePayLink(ctx, req.GetToken())
	if errors.Is(err, app.ErrValidation) {
		return nil, status.Error(codes.InvalidArgument, "not a Pay now token")
	}
	if err != nil {
		s.log.ErrorContext(ctx, "billing: gRPC call failed", "error", err)
		return nil, status.Error(codes.Internal, "an unexpected error occurred")
	}
	out := &billingv1.ResolvePayLinkResponse{State: states[got.State]}
	if got.State != "live" {
		return out, nil
	}
	out.LinkId, out.LinkCreatedAtUnix = got.LinkID.String(), got.LinkCreatedAt.Unix()
	out.TenantId, out.InvoiceId, out.Number, out.Kind, out.Credits = got.TenantID.String(), got.InvoiceID.String(), got.Number, got.Kind, got.Credits
	out.CountryCode, out.Currency, out.BillToName, out.BillingEmail = got.CountryCode, got.Currency, got.BillToName, got.BillingEmail
	out.SubtotalMinor, out.TaxMinor, out.TotalMinor, out.OutstandingMinor = got.SubtotalMinor, got.TaxMinor, got.TotalMinor, got.OutstandingMinor
	out.IssuedAtUnix = got.IssuedAt.Unix()
	if got.DueAt != nil {
		out.DueAtUnix = got.DueAt.Unix()
	}
	for _, l := range got.Lines {
		out.Lines = append(out.Lines, &billingv1.PayLinkLine{Description: l.Description, Quantity: l.Quantity, NetMinor: l.NetMinor, TaxMinor: l.TaxMinor})
	}
	return out, nil
}

// IssueSourceInvoice implements billingv1.BillingServiceServer (task
// 10.5).
func (s *Server) IssueSourceInvoice(ctx context.Context, req *billingv1.IssueSourceInvoiceRequest) (*billingv1.IssueSourceInvoiceResponse, error) {
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	got, err := s.svc.IssueSourceInvoice(ctx, app.SourceInvoice{TenantID: tenant, SourceKey: req.GetSourceKey(),
		Description: req.GetDescription(), AmountMinor: req.GetAmountMinor(), PricesIncludeTax: req.GetPricesIncludeTax(),
		RevenueCode: req.GetRevenueCode(), Currency: req.GetCurrency(), PaymentTermsDays: int(req.GetPaymentTermsDays())})
	if err != nil {
		return nil, s.sourceStatus(ctx, "issuing a source invoice", err)
	}
	return &billingv1.IssueSourceInvoiceResponse{InvoiceId: got.InvoiceID.String(), Number: got.Number}, nil
}

// CreditSourceInvoice implements billingv1.BillingServiceServer (task
// 10.5).
func (s *Server) CreditSourceInvoice(ctx context.Context, req *billingv1.CreditSourceInvoiceRequest) (*billingv1.CreditSourceInvoiceResponse, error) {
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	id, err := s.svc.CreditSourceInvoice(ctx, tenant, req.GetSourceKey(), req.GetReason())
	if err != nil {
		return nil, s.sourceStatus(ctx, "crediting a source invoice", err)
	}
	return &billingv1.CreditSourceInvoiceResponse{CreditNoteId: id.String()}, nil
}

// GetAssetStanding implements billingv1.BillingServiceServer (task
// 11.6).
func (s *Server) GetAssetStanding(ctx context.Context, req *billingv1.GetAssetStandingRequest) (*billingv1.GetAssetStandingResponse, error) {
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	source, err := uuid.Parse(req.GetSourceId())
	if err != nil || req.GetSourceType() == "" {
		return nil, status.Error(codes.InvalidArgument, "source_type and a source_id UUID are required")
	}
	found, unpaid, err := s.svc.AssetStanding(ctx, tenant, req.GetSourceType(), source)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: gRPC call failed", "error", err)
		return nil, status.Error(codes.Internal, "an unexpected error occurred")
	}
	return &billingv1.GetAssetStandingResponse{Found: found, UnpaidInvoices: int32(unpaid)}, nil //nolint:gosec // a count of invoices
}

func (s *Server) sourceStatus(ctx context.Context, what string, err error) error {
	switch {
	case errors.Is(err, app.ErrValidation):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, app.ErrNoProfile):
		return status.Error(codes.FailedPrecondition, "the account has no billing profile yet")
	case errors.Is(err, app.ErrNotFound):
		return status.Error(codes.NotFound, "no invoice for that source")
	case errors.Is(err, app.ErrInvoicePaid), errors.Is(err, app.ErrCannotCredit), errors.Is(err, app.ErrNoBillingRules):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	s.log.ErrorContext(ctx, "billing: "+what+" failed", "error", err)
	return status.Error(codes.Internal, what+" failed")
}

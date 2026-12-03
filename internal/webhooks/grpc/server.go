// Package grpc serves webhooks' internal API (proto/webhooks/v1, task
// 8.5) to other VASPRO services, accounts first. Never exposed to
// clients.
package grpc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	webhooksv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/webhooks/v1"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
)

// Server implements webhooksv1.WebhooksServiceServer over app.Service.
type Server struct {
	webhooksv1.UnimplementedWebhooksServiceServer
	svc *app.Service
	log *slog.Logger
}

// Register adds webhooks' gRPC service to s. log may be nil.
func Register(s *gogrpc.Server, svc *app.Service, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	webhooksv1.RegisterWebhooksServiceServer(s, &Server{svc: svc, log: log})
}

// HasVerifiedEndpoint implements webhooksv1.WebhooksServiceServer.
func (s *Server) HasVerifiedEndpoint(ctx context.Context, req *webhooksv1.HasVerifiedEndpointRequest) (*webhooksv1.HasVerifiedEndpointResponse, error) {
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil || tenant == uuid.Nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be an account ID")
	}
	has, err := s.svc.HasVerifiedEndpoint(ctx, tenant, req.GetEnvironment())
	if errors.Is(err, app.ErrValidation) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		s.log.ErrorContext(ctx, "webhooks: gRPC call failed", "error", err)
		return nil, status.Error(codes.Internal, "an unexpected error occurred")
	}
	return &webhooksv1.HasVerifiedEndpointResponse{Has: has}, nil
}

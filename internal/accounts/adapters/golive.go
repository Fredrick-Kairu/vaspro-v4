package adapters

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
	webhooksv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/webhooks/v1"
)

// GoLiveSources answer the go-live checklist's items accounts doesn't
// hold (task 8.5): the ledger's live top-up and webhooks' verified live
// endpoint.
type GoLiveSources interface {
	HasLiveTopup(ctx context.Context, tenant uuid.UUID) (bool, error)
	HasVerifiedLiveEndpoint(ctx context.Context, tenant uuid.UUID) (bool, error)
}

// GRPCGoLive implements GoLiveSources over the ledger's and webhooks'
// gRPC APIs.
type GRPCGoLive struct {
	ledger   ledgerv1.LedgerServiceClient
	webhooks webhooksv1.WebhooksServiceClient
	conns    []*gogrpc.ClientConn
}

// DialGoLive connects lazily to the ledger and webhooks (plaintext on the
// internal network; mTLS is Phase 17), so accounts starts while either is
// down.
func DialGoLive(ledgerAddr, webhooksAddr string) (*GRPCGoLive, error) {
	l, err := gogrpc.NewClient(ledgerAddr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing the ledger at %s: %w", ledgerAddr, err)
	}
	w, err := gogrpc.NewClient(webhooksAddr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("adapters: dialing webhooks at %s: %w", webhooksAddr, err)
	}
	return &GRPCGoLive{ledger: ledgerv1.NewLedgerServiceClient(l), webhooks: webhooksv1.NewWebhooksServiceClient(w), conns: []*gogrpc.ClientConn{l, w}}, nil
}

func (g *GRPCGoLive) HasLiveTopup(ctx context.Context, tenant uuid.UUID) (bool, error) {
	resp, err := g.ledger.HasLiveTopup(ctx, &ledgerv1.HasLiveTopupRequest{TenantId: tenant.String()})
	if err != nil {
		return false, fmt.Errorf("adapters: asking the ledger for a live top-up: %w", err)
	}
	return resp.GetHas(), nil
}

func (g *GRPCGoLive) HasVerifiedLiveEndpoint(ctx context.Context, tenant uuid.UUID) (bool, error) {
	resp, err := g.webhooks.HasVerifiedEndpoint(ctx, &webhooksv1.HasVerifiedEndpointRequest{TenantId: tenant.String(), Environment: "live"})
	if err != nil {
		return false, fmt.Errorf("adapters: asking webhooks for a verified endpoint: %w", err)
	}
	return resp.GetHas(), nil
}

// Close closes both connections.
func (g *GRPCGoLive) Close() error {
	for _, c := range g.conns {
		_ = c.Close()
	}
	return nil
}

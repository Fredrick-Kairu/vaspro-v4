package adapters

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"
)

// Billing is what ussd asks billing (task 11.6): whether an asset still
// owes, before its previous owner reclaims a channel or range released
// for non-payment.
type Billing interface {
	AssetStanding(ctx context.Context, tenant uuid.UUID, sourceType string, sourceID uuid.UUID) (found bool, unpaid int, err error)
}

// GRPCBilling is Billing over billing's gRPC API.
type GRPCBilling struct {
	client billingv1.BillingServiceClient
	conn   *gogrpc.ClientConn
}

var _ Billing = (*GRPCBilling)(nil)

// DialBilling connects lazily to billing's gRPC API at addr (plaintext on
// the internal network; mTLS is Phase 17); calls fail closed while it's
// down.
func DialBilling(addr string) (*GRPCBilling, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing billing at %s: %w", addr, err)
	}
	return &GRPCBilling{client: billingv1.NewBillingServiceClient(conn), conn: conn}, nil
}

// AssetStanding implements Billing.
func (b *GRPCBilling) AssetStanding(ctx context.Context, tenant uuid.UUID, sourceType string, sourceID uuid.UUID) (bool, int, error) {
	resp, err := b.client.GetAssetStanding(ctx, &billingv1.GetAssetStandingRequest{TenantId: tenant.String(), SourceType: sourceType,
		SourceId: sourceID.String()})
	if err != nil {
		return false, 0, fmt.Errorf("adapters: an asset's standing: %w", err)
	}
	return resp.GetFound(), int(resp.GetUnpaidInvoices()), nil
}

// Close closes the connection.
func (b *GRPCBilling) Close() error { return b.conn.Close() }

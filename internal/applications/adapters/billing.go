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

	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"
)

var (
	// ErrNoBillingProfile: billing can't invoice the account yet; retried.
	ErrNoBillingProfile = errors.New("adapters: the account has no billing profile yet")
	// ErrInvoicePaid: something is paid on the invoice, so a lapse doesn't
	// clear it; its payment activates instead.
	ErrInvoicePaid = errors.New("adapters: the invoice has a payment")
	// ErrNoInvoice: billing has no invoice for the source.
	ErrNoInvoice = errors.New("adapters: no invoice for the source")
)

// SourceInvoice is an approved network's setup fee as billing invoices it
// (task 10.5, OQ-54).
type SourceInvoice struct {
	TenantID         uuid.UUID
	SourceKey        string // application_item:<id>
	Description      string
	AmountMinor      int64
	PricesIncludeTax bool
	RevenueCode      string
	Currency         string
	PaymentTermsDays int
}

// Billing is what applications asks billing: an approved network's
// one-off invoice, once per source, and a lapse's credit note.
type Billing interface {
	IssueSourceInvoice(ctx context.Context, in SourceInvoice) (uuid.UUID, error)
	CreditSourceInvoice(ctx context.Context, tenant uuid.UUID, sourceKey, reason string) error
}

// GRPCBilling is Billing over billing's gRPC API.
type GRPCBilling struct {
	client billingv1.BillingServiceClient
	conn   *gogrpc.ClientConn
}

// DialBilling connects lazily to billing's gRPC API at addr.
func DialBilling(addr string) (*GRPCBilling, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing billing at %s: %w", addr, err)
	}
	return &GRPCBilling{client: billingv1.NewBillingServiceClient(conn), conn: conn}, nil
}

// IssueSourceInvoice returns the invoice's ID: a new one, or the source's
// own when billing already has it.
func (b *GRPCBilling) IssueSourceInvoice(ctx context.Context, in SourceInvoice) (uuid.UUID, error) {
	resp, err := b.client.IssueSourceInvoice(ctx, &billingv1.IssueSourceInvoiceRequest{TenantId: in.TenantID.String(),
		SourceKey: in.SourceKey, Description: in.Description, AmountMinor: in.AmountMinor, PricesIncludeTax: in.PricesIncludeTax,
		RevenueCode: in.RevenueCode, Currency: in.Currency, PaymentTermsDays: int32(in.PaymentTermsDays)}) //nolint:gosec // 1 to 90
	if status.Code(err) == codes.FailedPrecondition {
		return uuid.Nil, ErrNoBillingProfile
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("adapters: issuing the setup fee's invoice: %w", err)
	}
	id, err := uuid.Parse(resp.GetInvoiceId())
	if err != nil {
		return uuid.Nil, fmt.Errorf("adapters: billing answered an invoice ID that isn't one: %w", err)
	}
	return id, nil
}

// CreditSourceInvoice clears the source's unpaid invoice.
func (b *GRPCBilling) CreditSourceInvoice(ctx context.Context, tenant uuid.UUID, sourceKey, reason string) error {
	_, err := b.client.CreditSourceInvoice(ctx, &billingv1.CreditSourceInvoiceRequest{TenantId: tenant.String(),
		SourceKey: sourceKey, Reason: reason})
	switch status.Code(err) {
	case codes.OK:
		return nil
	case codes.FailedPrecondition:
		return ErrInvoicePaid
	case codes.NotFound:
		return ErrNoInvoice
	}
	return fmt.Errorf("adapters: crediting the setup fee's invoice: %w", err)
}

// Close closes the connection.
func (b *GRPCBilling) Close() error { return b.conn.Close() }

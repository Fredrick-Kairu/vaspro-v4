package adapters

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	billingv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/billing/v1"
)

// ErrBillingUnavailable: billing couldn't be asked about a Pay now link.
var ErrBillingUnavailable = errors.New("adapters: billing is unavailable")

// PayLink is a Pay now link as billing answers it (task 9.7-2). State
// is live, unknown, paid, void, expired or revoked; the rest is set only
// when live.
type PayLink struct {
	State            string
	LinkID           uuid.UUID
	LinkCreatedAt    time.Time
	TenantID         uuid.UUID
	InvoiceID        uuid.UUID
	Number           string
	Kind             string
	Credits          string // receivable, or main_wallet for a top-up request
	CountryCode      string
	Currency         string
	BillToName       string
	BillingEmail     string // for the card provider (task 9.7b-2), never shown
	SubtotalMinor    int64
	TaxMinor         int64
	TotalMinor       int64
	OutstandingMinor int64
	IssuedAt         time.Time
	DueAt            *time.Time
	Lines            []PayLinkLine
}

// PayLinkLine is one of the invoice's lines, for the page.
type PayLinkLine struct {
	Description string
	Quantity    string
	NetMinor    int64
	TaxMinor    int64
}

// Billing is what payments asks billing.
type Billing interface {
	ResolvePayLink(ctx context.Context, token string) (PayLink, error)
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
	return NewGRPCBilling(conn), nil
}

// NewGRPCBilling uses an existing connection.
func NewGRPCBilling(conn *gogrpc.ClientConn) *GRPCBilling {
	return &GRPCBilling{client: billingv1.NewBillingServiceClient(conn), conn: conn}
}

var linkStates = map[billingv1.PayLinkState]string{
	billingv1.PayLinkState_PAY_LINK_STATE_LIVE: "live", billingv1.PayLinkState_PAY_LINK_STATE_UNKNOWN: "unknown",
	billingv1.PayLinkState_PAY_LINK_STATE_PAID: "paid", billingv1.PayLinkState_PAY_LINK_STATE_VOID: "void",
	billingv1.PayLinkState_PAY_LINK_STATE_EXPIRED: "expired", billingv1.PayLinkState_PAY_LINK_STATE_REVOKED: "revoked",
}

// ResolvePayLink implements Billing. A token billing refuses as
// malformed is unknown; anything else going wrong is
// ErrBillingUnavailable.
func (b *GRPCBilling) ResolvePayLink(ctx context.Context, token string) (PayLink, error) {
	resp, err := b.client.ResolvePayLink(ctx, &billingv1.ResolvePayLinkRequest{Token: token})
	if status.Code(err) == codes.InvalidArgument {
		return PayLink{State: "unknown"}, nil
	}
	if err != nil {
		return PayLink{}, fmt.Errorf("%w: %w", ErrBillingUnavailable, err)
	}
	state, ok := linkStates[resp.GetState()]
	if !ok {
		return PayLink{}, fmt.Errorf("%w: an unknown link state %v", ErrBillingUnavailable, resp.GetState())
	}
	out := PayLink{State: state}
	if state != "live" {
		return out, nil
	}
	ids := map[string]*uuid.UUID{resp.GetLinkId(): &out.LinkID, resp.GetTenantId(): &out.TenantID, resp.GetInvoiceId(): &out.InvoiceID}
	for raw, dst := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			return PayLink{}, fmt.Errorf("%w: a malformed ID from billing", ErrBillingUnavailable)
		}
		*dst = id
	}
	out.LinkCreatedAt, out.IssuedAt = time.Unix(resp.GetLinkCreatedAtUnix(), 0).UTC(), time.Unix(resp.GetIssuedAtUnix(), 0).UTC()
	if resp.GetDueAtUnix() != 0 {
		due := time.Unix(resp.GetDueAtUnix(), 0).UTC()
		out.DueAt = &due
	}
	out.Number, out.Kind, out.Credits = resp.GetNumber(), resp.GetKind(), resp.GetCredits()
	out.CountryCode, out.Currency, out.BillToName = resp.GetCountryCode(), resp.GetCurrency(), resp.GetBillToName()
	out.BillingEmail = resp.GetBillingEmail()
	out.SubtotalMinor, out.TaxMinor, out.TotalMinor, out.OutstandingMinor = resp.GetSubtotalMinor(), resp.GetTaxMinor(), resp.GetTotalMinor(), resp.GetOutstandingMinor()
	for _, l := range resp.GetLines() {
		out.Lines = append(out.Lines, PayLinkLine{Description: l.GetDescription(), Quantity: l.GetQuantity(), NetMinor: l.GetNetMinor(), TaxMinor: l.GetTaxMinor()})
	}
	return out, nil
}

// Close closes the connection.
func (b *GRPCBilling) Close() error { return b.conn.Close() }

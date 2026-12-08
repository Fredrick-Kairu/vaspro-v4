package adapters

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
)

// Posting is one of billing's ledger postings (data model §6, task
// 9.6): an invoice's issue, its void, and later payments and credit
// notes. The key makes a repeat a replay, so a posting retried by the
// sweeper is made once.
type Posting struct {
	TenantID      uuid.UUID
	Key           string // e.g. invoice:<invoice>, invoice_void:<invoice>
	Type          string // the ledger's txn_type: invoice, reversal
	Description   string
	ReferenceType string // invoice
	ReferenceID   uuid.UUID
	Currency      string
	// Voids is the issue posting a void reverses; the ledger checks the
	// lines are its exact mirror.
	Voids *uuid.UUID
	Lines []domain.LedgerLine
}

// ErrInsufficientBalance: the ledger refused a posting that would spend
// more than a wallet holds (BAL-4001), so nothing was posted.
var ErrInsufficientBalance = errors.New("adapters: not enough in the wallet")

// Ledger is what billing asks the ledger.
type Ledger interface {
	Post(ctx context.Context, p Posting) (uuid.UUID, error)
}

// GRPCLedger is Ledger over the ledger's gRPC API.
type GRPCLedger struct {
	client ledgerv1.LedgerServiceClient
	conn   *gogrpc.ClientConn
}

// DialLedger connects lazily to the ledger's gRPC API at addr, so
// billing starts while the ledger is down; the sweeper posts later.
func DialLedger(addr string) (*GRPCLedger, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing the ledger at %s: %w", addr, err)
	}
	return NewGRPCLedger(conn), nil
}

// NewGRPCLedger is a GRPCLedger over an existing connection (tests).
func NewGRPCLedger(conn *gogrpc.ClientConn) *GRPCLedger {
	return &GRPCLedger{client: ledgerv1.NewLedgerServiceClient(conn), conn: conn}
}

// Post implements Ledger.
func (l *GRPCLedger) Post(ctx context.Context, p Posting) (uuid.UUID, error) {
	posting := &ledgerv1.Posting{
		IdempotencyKey: p.Key, Type: p.Type, Description: p.Description,
		ReferenceType: p.ReferenceType, ReferenceId: p.ReferenceID.String(),
	}
	if p.Voids != nil {
		posting.ReversesTransactionId = p.Voids.String()
	}
	for _, line := range p.Lines {
		dir := "C"
		if line.Debit {
			dir = "D"
		}
		posting.Lines = append(posting.Lines, &ledgerv1.Line{
			Account:   &ledgerv1.AccountRef{Type: line.AccountType, ServiceCode: line.ServiceCode, Currency: p.Currency},
			Direction: dir, AmountMinor: line.AmountMinor, TaxCode: line.TaxCode,
		})
	}
	res, err := l.client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: p.TenantID.String(), Posting: posting})
	if err != nil {
		if reasonOf(err) == "BAL-4001" {
			return uuid.Nil, fmt.Errorf("%w: %w", ErrInsufficientBalance, err)
		}
		return uuid.Nil, fmt.Errorf("adapters: posting %s: %w", p.Key, err)
	}
	id, err := uuid.Parse(res.GetTransactionId())
	if err != nil {
		return uuid.Nil, fmt.Errorf("adapters: the ledger's transaction ID: %w", err)
	}
	return id, nil
}

// Close closes the connection.
func (l *GRPCLedger) Close() error { return l.conn.Close() }

// reasonOf is the ledger's VASPRO code, its ErrorInfo reason.
func reasonOf(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return ""
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

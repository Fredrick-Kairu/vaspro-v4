package adapters_test

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
)

// stubLedger records the request and answers with err, or a transaction.
type stubLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	got *ledgerv1.PostTransactionRequest
	err error
	txn string
}

func (s *stubLedger) PostTransaction(_ context.Context, req *ledgerv1.PostTransactionRequest) (*ledgerv1.PostTransactionResponse, error) {
	s.got = req
	if s.err != nil {
		return nil, s.err
	}
	return &ledgerv1.PostTransactionResponse{TransactionId: s.txn}, nil
}

func dial(t *testing.T, srv ledgerv1.LedgerServiceServer) *adapters.GRPCLedger {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := gogrpc.NewServer()
	ledgerv1.RegisterLedgerServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	l := adapters.NewGRPCLedger(conn)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func vasproError(t *testing.T, code codes.Code, reason string) error {
	t.Helper()
	st, err := status.New(code, "refused").WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: "ledger.vaspro.io"})
	if err != nil {
		t.Fatal(err)
	}
	return st.Err()
}

// TestGRPCLedger_Post: billing's postings as the ledger receives them
// (tasks 9.6 and 9.7), and BAL-4001 read as not enough in the wallet.
func TestGRPCLedger_Post(t *testing.T) {
	txn := uuid.New()
	srv := &stubLedger{txn: txn.String()}
	l := dial(t, srv)
	tenant, invoice, issue := uuid.New(), uuid.New(), uuid.New()
	got, err := l.Post(context.Background(), adapters.Posting{
		TenantID: tenant, Key: "invoice_void:" + invoice.String(), Type: "reversal", Description: "VKE-INV-000001",
		ReferenceType: "invoice", ReferenceID: invoice, Currency: "KES", Voids: &issue,
		Lines: []domain.LedgerLine{
			{AccountType: "receivable", AmountMinor: 116000},
			{AccountType: "revenue", ServiceCode: "ussd", Debit: true, AmountMinor: 100000},
			{AccountType: "tax_payable", Debit: true, AmountMinor: 16000, TaxCode: "VAT"},
		},
	})
	if err != nil || got != txn {
		t.Fatalf("Post = %s, %v", got, err)
	}
	p := srv.got.GetPosting()
	if srv.got.GetTenantId() != tenant.String() || p.GetIdempotencyKey() != "invoice_void:"+invoice.String() || p.GetType() != "reversal" ||
		p.GetReversesTransactionId() != issue.String() || p.GetReferenceId() != invoice.String() || len(p.GetLines()) != 3 {
		t.Fatalf("request %v", srv.got)
	}
	vat := p.GetLines()[2]
	if vat.GetDirection() != "D" || vat.GetTaxCode() != "VAT" || vat.GetAccount().GetCurrency() != "KES" || vat.GetAccount().GetType() != "tax_payable" ||
		p.GetLines()[0].GetDirection() != "C" || p.GetLines()[1].GetAccount().GetServiceCode() != "ussd" {
		t.Fatalf("lines %v", p.GetLines())
	}

	srv.err = vasproError(t, codes.FailedPrecondition, "BAL-4001")
	if _, err := l.Post(context.Background(), adapters.Posting{TenantID: tenant, Key: "k", Lines: nil}); !errors.Is(err, adapters.ErrInsufficientBalance) {
		t.Fatalf("BAL-4001: %v", err)
	}
	srv.err = vasproError(t, codes.InvalidArgument, "VAL-4000")
	if _, err := l.Post(context.Background(), adapters.Posting{TenantID: tenant, Key: "k"}); err == nil || errors.Is(err, adapters.ErrInsufficientBalance) {
		t.Fatalf("another code: %v", err)
	}
	srv.err = status.Error(codes.Unavailable, "down")
	if _, err := l.Post(context.Background(), adapters.Posting{TenantID: tenant, Key: "k"}); err == nil || errors.Is(err, adapters.ErrInsufficientBalance) {
		t.Fatalf("the ledger down: %v", err)
	}
}

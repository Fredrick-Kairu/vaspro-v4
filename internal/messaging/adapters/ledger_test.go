package adapters

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
)

// recordingLedger stands in for the ledger: it records each request and
// answers with the configured error reason, if any.
type recordingLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	mu     sync.Mutex
	got    []proto.Message
	reason string
	// autoBuy, when set, is what the next hold answers it bought.
	autoBuy *ledgerv1.AutoBuyPurchase
}

func (r *recordingLedger) answer(req proto.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, req)
	if r.reason == "" {
		return nil
	}
	st, _ := status.New(codes.FailedPrecondition, "refused").WithDetails(&errdetails.ErrorInfo{Reason: r.reason, Domain: "ledger.vaspro.io"})
	return st.Err()
}

func (r *recordingLedger) RateFor(_ context.Context, req *ledgerv1.RateForRequest) (*ledgerv1.RateForResponse, error) {
	if err := r.answer(req); err != nil {
		return nil, err
	}
	return &ledgerv1.RateForResponse{RateCardId: uuid.NewString(), TokensPerEvent: "1.5", PricesIncludeTax: true}, nil
}

func (r *recordingLedger) PlaceHold(_ context.Context, req *ledgerv1.PlaceHoldRequest) (*ledgerv1.PlaceHoldResponse, error) {
	return &ledgerv1.PlaceHoldResponse{AutoBuy: r.autoBuy}, r.answer(req)
}

func (r *recordingLedger) CaptureHold(_ context.Context, req *ledgerv1.CaptureHoldRequest) (*ledgerv1.CaptureHoldResponse, error) {
	return &ledgerv1.CaptureHoldResponse{}, r.answer(req)
}

func (r *recordingLedger) ReleaseHold(_ context.Context, req *ledgerv1.ReleaseHoldRequest) (*ledgerv1.ReleaseHoldResponse, error) {
	return &ledgerv1.ReleaseHoldResponse{}, r.answer(req)
}

func (r *recordingLedger) last() proto.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got[len(r.got)-1]
}

func ledgerClient(t *testing.T, srv *recordingLedger) *GRPCLedger {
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
	l := NewGRPCLedger(conn)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// TestGRPCLedger sends exactly the requests task 7.6 needs.
func TestGRPCLedger(t *testing.T) {
	srv := &recordingLedger{}
	l := ledgerClient(t, srv)
	ctx := context.Background()
	tenant, msg := uuid.New(), uuid.New()
	at := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)

	rate, err := l.RateFor(ctx, RateQuery{Tenant: tenant, Country: "KE", Operator: "SAFARICOM", Variant: "promotional", At: at})
	if err != nil || !rate.Equal(decimal.RequireFromString("1.5")) {
		t.Fatalf("RateFor = %s, %v", rate, err)
	}
	if want := (&ledgerv1.RateForRequest{TenantId: tenant.String(), ServiceCode: "sms", CountryCode: "KE", OperatorCode: "SAFARICOM", Variant: "promotional", AtUnix: at.Unix()}); !proto.Equal(srv.last(), want) {
		t.Errorf("RateFor sent %v, want %v", srv.last(), want)
	}

	ref := HoldRef{Type: HoldMessage, ID: msg}
	if b, err := l.HoldTokens(ctx, TokenHold{Tenant: tenant, Ref: ref, Currency: "KES", Tokens: decimal.RequireFromString("4.5"), ExpiresAt: at.Add(49 * time.Hour)}); err != nil || b != nil {
		t.Fatalf("%+v, %v", b, err)
	}
	if want := (&ledgerv1.PlaceHoldRequest{
		TenantId: tenant.String(), Account: &ledgerv1.AccountRef{Type: "service_wallet", ServiceCode: "sms", Currency: "KES"},
		ReferenceType: "message", ReferenceId: msg.String(), Tokens: "4.5", ExpiresAtUnix: at.Add(49 * time.Hour).Unix(),
	}); !proto.Equal(srv.last(), want) {
		t.Errorf("HoldTokens sent %v, want %v", srv.last(), want)
	}

	// A hold whose auto-buy bought first says what it bought (task 8.2b).
	txn := uuid.New()
	srv.autoBuy = &ledgerv1.AutoBuyPurchase{Tokens: "1000", CostMinor: 80000, LotId: uuid.NewString(), TransactionId: txn.String()}
	b, err := l.HoldTokens(ctx, TokenHold{Tenant: tenant, Ref: HoldRef{Type: HoldMessage, ID: uuid.New()}, Currency: "XTS", Tokens: decimal.NewFromInt(1), ExpiresAt: at.Add(time.Hour)})
	if err != nil || b == nil || !b.Tokens.Equal(decimal.NewFromInt(1000)) || b.CostMinor != 80000 || b.TransactionID != txn {
		t.Fatalf("the auto-buy %+v, %v", b, err)
	}
	srv.autoBuy = nil

	batch := HoldRef{Type: HoldBatch, ID: uuid.New()}
	if err := l.SettleHold(ctx, tenant, batch, decimal.RequireFromString("380"), 380); err != nil {
		t.Fatal(err)
	}
	if want := (&ledgerv1.CaptureHoldRequest{TenantId: tenant.String(), ReferenceType: "message_batch", ReferenceId: batch.ID.String(), CapturedTokens: "380", Events: 380}); !proto.Equal(srv.last(), want) {
		t.Errorf("SettleHold sent %v, want %v", srv.last(), want)
	}
	if err := l.SettleHold(ctx, tenant, ref, decimal.Zero, 0); err != nil {
		t.Fatal(err)
	}
	if want := (&ledgerv1.ReleaseHoldRequest{TenantId: tenant.String(), ReferenceType: "message", ReferenceId: msg.String()}); !proto.Equal(srv.last(), want) {
		t.Errorf("nothing billable sent %v, want a release %v", srv.last(), want)
	}
}

// TestGRPCLedger_Errors: the ledger's codes become this package's errors.
func TestGRPCLedger_Errors(t *testing.T) {
	ctx := context.Background()
	for reason, want := range map[string]error{"BAL-4008": ErrNoRate, "BAL-4002": ErrInsufficientTokens} {
		t.Run(reason, func(t *testing.T) {
			l := ledgerClient(t, &recordingLedger{reason: reason})
			var err error
			if reason == "BAL-4008" {
				_, err = l.RateFor(ctx, RateQuery{Tenant: uuid.New(), Country: "KE", At: time.Now()})
			} else {
				_, err = l.HoldTokens(ctx, TokenHold{Tenant: uuid.New(), Ref: HoldRef{Type: HoldMessage, ID: uuid.New()}, Currency: "KES", Tokens: decimal.NewFromInt(1), ExpiresAt: time.Now()})
			}
			if !errors.Is(err, want) {
				t.Fatalf("%v, want %v", err, want)
			}
		})
	}
	l := ledgerClient(t, &recordingLedger{reason: "SYS-9000"})
	_, err := l.HoldTokens(ctx, TokenHold{Tenant: uuid.New(), Ref: HoldRef{Type: HoldMessage, ID: uuid.New()}, Currency: "KES", Tokens: decimal.NewFromInt(1), ExpiresAt: time.Now()})
	if err == nil || errors.Is(err, ErrNoRate) || errors.Is(err, ErrInsufficientTokens) {
		t.Fatalf("another code: %v", err)
	}
}

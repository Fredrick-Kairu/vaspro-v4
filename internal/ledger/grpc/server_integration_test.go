//go:build integration

package grpc_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
	ledgergrpc "github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/grpc"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	ledgerv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/ledger/v1"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/tenantcheck"
)

var now = time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)

// newClient serves the ledger's gRPC API over an in-memory listener,
// backed by a real app.Service on real Postgres as ledger_app.
func newClient(t *testing.T) ledgerv1.LedgerServiceClient {
	t.Helper()
	client, _ := newClientWithDB(t)
	return client
}

// newClientWithDB is newClient, also returning the superuser pool for
// arranging rows the API can't write without staff.
func newClientWithDB(t *testing.T) (ledgerv1.LedgerServiceClient, *vasdb.Pool) {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/ledger"))
	if _, err := pg.Pool.Exec(ctx, `CREATE ROLE ledger_app LOGIN PASSWORD 'ledger_app'; GRANT ledger_service TO ledger_app;`); err != nil {
		t.Fatal(err)
	}
	pool, err := vasdb.NewPool(ctx, pg.RoleDSN("ledger_app", "ledger_app")+"&search_path=ledger,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	sb, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(app.Deps{Pool: pool, Clock: testkit.NewClock(now), Accounts: tenantcheck.New(), Sandboxes: map[string]*packs.Sandbox{"KE": sb}})
	// The SMS list price, KES 0.80 (staff entry is 3.4b's API).
	if _, err := pg.Pool.Exec(ctx, `
		INSERT INTO ledger.token_prices (id, service_code, currency, minor_per_token, status, effective_from, created_by, approved_by)
		VALUES ($1, 'sms', 'KES', 80, 'active', '2026-01-01', $2, $3)`, uuid.New(), uuid.New(), uuid.New()); err != nil {
		t.Fatal(err)
	}

	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	ledgergrpc.Register(srv, svc, nil)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return ledgerv1.NewLedgerServiceClient(conn), pg.Pool
}

// wantStatus checks the gRPC code and, when reason isn't empty, the
// ErrorInfo detail carrying the VASPRO code.
func wantStatus(t *testing.T, err error, code codes.Code, reason string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	if reason == "" {
		return
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			if info.GetReason() != reason || info.GetDomain() != "ledger.vaspro.io" {
				t.Fatalf("ErrorInfo %s/%s, want %s", info.GetDomain(), info.GetReason(), reason)
			}
			return
		}
	}
	t.Fatalf("%v carries no ErrorInfo, want reason %s", err, reason)
}

var (
	mainKES  = &ledgerv1.AccountRef{Type: "main_wallet", Currency: "KES"}
	smsKES   = &ledgerv1.AccountRef{Type: "service_wallet", ServiceCode: "sms", Currency: "KES"}
	mpesaKES = &ledgerv1.AccountRef{Type: "provider_clearing", Rail: "mpesa_ke", Currency: "KES"}
)

func line(acct *ledgerv1.AccountRef, dir string, amount int64) *ledgerv1.Line {
	return &ledgerv1.Line{Account: acct, Direction: dir, AmountMinor: amount}
}

func posting(typ string, lines ...*ledgerv1.Line) *ledgerv1.Posting {
	return &ledgerv1.Posting{IdempotencyKey: uuid.NewString(), Type: typ, Description: "test", Lines: lines}
}

func TestLedgerService_PostHoldCaptureRelease(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()

	topup := &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: posting("topup", line(mpesaKES, "D", 1300000), line(mainKES, "C", 1300000))}
	res, err := client.PostTransaction(ctx, topup)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetReplayed() || len(res.GetLines()) != 2 || res.GetLines()[0].GetAccountId() == "" {
		t.Fatalf("top-up: %+v", res)
	}
	again, err := client.PostTransaction(ctx, topup)
	if err != nil || !again.GetReplayed() || again.GetTransactionId() != res.GetTransactionId() {
		t.Fatalf("replay: %+v, %v", again, err)
	}
	bought, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(),
		ServiceCode: "sms", Currency: "KES", Tokens: "10000"})
	if err != nil || bought.GetCostMinor() != 800000 || bought.GetMinorPerToken() != "80" || bought.GetLotId() == "" {
		t.Fatalf("purchase: %+v, %v", bought, err)
	}

	ref := uuid.NewString()
	hold, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: smsKES,
		ReferenceType: "campaign", ReferenceId: ref, Tokens: "400", ExpiresAtUnix: now.Add(time.Hour).Unix()})
	if err != nil || hold.GetHold().GetStatus() != "active" || hold.GetHold().GetTokens() != "400" || hold.GetHold().GetAmountMinor() != 32000 {
		t.Fatalf("hold: %+v, %v", hold, err)
	}
	captured, err := client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{TenantId: tenant, ReferenceType: "campaign", ReferenceId: ref, CapturedTokens: "380"})
	if err != nil || captured.GetHold().GetStatus() != "captured" || captured.GetHold().GetCapturedTokens() != "380" || captured.GetHold().GetSettled() {
		t.Fatalf("capture: %+v, %v", captured, err)
	}

	bals, err := client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	var sms *ledgerv1.AccountBalance
	for _, b := range bals.GetAccounts() {
		if b.GetAccount().GetType() == "service_wallet" {
			sms = b
		}
	}
	if sms == nil || sms.GetBalanceMinor() != 800000 || sms.GetHeldTokens() != "380" || sms.GetTokensAvailable() != "9620" || sms.GetTokensRemaining() != "10000" {
		t.Fatalf("SMS wallet %+v", sms)
	}

	other := uuid.NewString()
	if _, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: smsKES,
		ReferenceType: "campaign", ReferenceId: other, Tokens: "1.5", ExpiresAtUnix: now.Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	released, err := client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{TenantId: tenant, ReferenceType: "campaign", ReferenceId: other})
	if err != nil || released.GetHold().GetStatus() != "released" {
		t.Fatalf("release: %+v, %v", released, err)
	}

	system, err := client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{})
	if err != nil || len(system.GetAccounts()) != 1 || system.GetAccounts()[0].GetBalanceMinor() != 1300000 {
		t.Fatalf("VASPRO's balances: %+v, %v", system, err)
	}
}

func TestLedgerService_Errors(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	future := now.Add(time.Hour).Unix()

	topup := &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: posting("topup", line(mpesaKES, "D", 1000), line(mainKES, "C", 1000))}
	if _, err := client.PostTransaction(ctx, topup); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		call   func() error
		code   codes.Code
		reason string
	}{
		{"insufficient balance", func() error {
			_, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(),
				ServiceCode: "sms", Currency: "KES", Tokens: "13"}) // 10.40 against 10.00
			return err
		}, codes.FailedPrecondition, "BAL-4001"},
		{"no price for the service", func() error {
			_, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(),
				ServiceCode: "whatsapp", Currency: "KES", Tokens: "1"})
			return err
		}, codes.FailedPrecondition, "BAL-4005"},
		{"tokens that aren't a decimal", func() error {
			_, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(),
				ServiceCode: "sms", Currency: "KES", Tokens: "1e3"})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"a service wallet moves only through tokens", func() error {
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
				Posting: posting("token_purchase", line(mainKES, "D", 1), line(smsKES, "C", 1))})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"allocation is final", func() error {
			bonus := &ledgerv1.AccountRef{Type: "bonus", Currency: "KES"}
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
				Posting: posting("refund", line(bonus, "D", 1), line(mainKES, "C", 1))})
			return err
		}, codes.InvalidArgument, "BAL-4004"},
		{"key reused for another posting", func() error {
			p := posting("topup", line(mpesaKES, "D", 5), line(mainKES, "C", 5))
			p.IdempotencyKey = topup.GetPosting().GetIdempotencyKey()
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: p})
			return err
		}, codes.AlreadyExists, "VAL-4001"},
		{"unbalanced", func() error {
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
				Posting: posting("topup", line(mpesaKES, "D", 5), line(mainKES, "C", 4))})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"a direction that isn't one letter", func() error {
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
				Posting: posting("topup", line(mpesaKES, "Debit", 5), line(mainKES, "C", 5))})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"no posting", func() error {
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"a malformed tenant", func() error {
			_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: "acme", Posting: topup.GetPosting()})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"a hold beyond the balance", func() error {
			_, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: mainKES,
				ReferenceType: "payout", ReferenceId: uuid.NewString(), AmountMinor: 1001, ExpiresAtUnix: future})
			return err
		}, codes.FailedPrecondition, "BAL-4001"},
		{"a hold with no tenant", func() error {
			_, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{Account: mainKES,
				ReferenceType: "payout", ReferenceId: uuid.NewString(), AmountMinor: 1, ExpiresAtUnix: future})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
		{"releasing an unknown hold", func() error {
			_, err := client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{TenantId: tenant, ReferenceType: "payout", ReferenceId: uuid.NewString()})
			return err
		}, codes.NotFound, "VAL-4003"},
		{"a malformed balances tenant", func() error {
			_, err := client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: "x"})
			return err
		}, codes.InvalidArgument, "VAL-4000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantStatus(t, tc.call(), tc.code, tc.reason) })
	}

	t.Run("a token hold beyond the tokens left is BAL-4002", func(t *testing.T) {
		_, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: smsKES,
			ReferenceType: "campaign", ReferenceId: uuid.NewString(), Tokens: "1", ExpiresAtUnix: future})
		wantStatus(t, err, codes.FailedPrecondition, "BAL-4002")
	})

	t.Run("auto-buy rules", func(t *testing.T) {
		set, err := client.SetAutoBuyRule(ctx, &ledgerv1.SetAutoBuyRuleRequest{TenantId: tenant, ServiceCode: "sms", Currency: "KES",
			BelowTokens: "100", BuyTokens: "1000", Enabled: true})
		if err != nil || set.GetRule().GetRuleId() == "" || set.GetRule().GetBuyTokens() != "1000" {
			t.Fatalf("set: %+v, %v", set, err)
		}
		list, err := client.ListAutoBuyRules(ctx, &ledgerv1.ListAutoBuyRulesRequest{TenantId: tenant})
		if err != nil || len(list.GetRules()) != 1 || !list.GetRules()[0].GetEnabled() {
			t.Fatalf("list: %+v, %v", list, err)
		}
		_, err = client.SetAutoBuyRule(ctx, &ledgerv1.SetAutoBuyRuleRequest{TenantId: tenant, ServiceCode: "sms", Currency: "KES",
			BelowTokens: "100", BuyTokens: "0", Enabled: true})
		wantStatus(t, err, codes.InvalidArgument, "VAL-4000")
		// Off again, so the cases below see no purchases.
		if _, err := client.SetAutoBuyRule(ctx, &ledgerv1.SetAutoBuyRuleRequest{TenantId: tenant, ServiceCode: "sms", Currency: "KES",
			BelowTokens: "100", BuyTokens: "1000", Enabled: false}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("hold state", func(t *testing.T) {
		if _, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(),
			ServiceCode: "sms", Currency: "KES", Tokens: "10"}); err != nil {
			t.Fatal(err)
		}
		ref := uuid.NewString()
		if _, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: smsKES,
			ReferenceType: "campaign", ReferenceId: ref, Tokens: "5", ExpiresAtUnix: future}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.ReleaseHold(ctx, &ledgerv1.ReleaseHoldRequest{TenantId: tenant, ReferenceType: "campaign", ReferenceId: ref}); err != nil {
			t.Fatal(err)
		}
		_, err := client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{TenantId: tenant, ReferenceType: "campaign", ReferenceId: ref, CapturedTokens: "5"})
		wantStatus(t, err, codes.FailedPrecondition, "BAL-4003")
	})

	t.Run("a money hold is captured with its posting", func(t *testing.T) {
		ref := uuid.NewString()
		if _, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: mainKES,
			ReferenceType: "payout", ReferenceId: ref, AmountMinor: 10, ExpiresAtUnix: future}); err != nil {
			t.Fatal(err)
		}
		_, err := client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{TenantId: tenant, ReferenceType: "payout", ReferenceId: ref, CapturedMinor: 10})
		wantStatus(t, err, codes.InvalidArgument, "VAL-4000")
	})
}

// TestLedgerService_RecordPayback: the rail reports a reversal's
// pay-back (task 3.7). A failure keeps it pending; success pays it back
// and posts the pay-back; a chargeback has none (VAL-4016).
func TestLedgerService_RecordPayback(t *testing.T) {
	ctx := context.Background()
	client, super := newClientWithDB(t)
	tenant := uuid.NewString()
	top, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
		Posting: posting("topup", line(mpesaKES, "D", 50_000), line(mainKES, "C", 50_000))})
	if err != nil {
		t.Fatal(err)
	}
	// A reversal already approved and posted: staff do that over HTTP.
	reversal := func(kind, status string) string {
		t.Helper()
		id := uuid.New()
		if _, err := super.Exec(ctx, `
			INSERT INTO ledger.reversals (id, tenant_id, original_transaction_id, amount_minor, reason, status, requested_by,
			                              approved_by, reversal_transaction_id, decided_at, kind, currency)
			VALUES ($1, $2, $3, 100, 'duplicate', $4, $5, $6, $3, now(), $7, 'KES')`,
			id, tenant, top.GetTransactionId(), status, uuid.New(), uuid.New(), kind); err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	pending := reversal("payback", "payback_pending")

	failed, err := client.RecordPayback(ctx, &ledgerv1.RecordPaybackRequest{TenantId: tenant, ReversalId: pending, Error: "timeout"})
	if err != nil || failed.GetStatus() != "payback_pending" || failed.GetPaybackAttempts() != 1 || failed.GetPaybackTransactionId() != "" {
		t.Fatalf("failure: %v, %v", failed, err)
	}
	paid, err := client.RecordPayback(ctx, &ledgerv1.RecordPaybackRequest{TenantId: tenant, ReversalId: pending, Succeeded: true, Reference: "R1"})
	if err != nil || paid.GetStatus() != "paid_back" || paid.GetPaybackTransactionId() == "" {
		t.Fatalf("success: %v, %v", paid, err)
	}

	_, err = client.RecordPayback(ctx, &ledgerv1.RecordPaybackRequest{TenantId: tenant, ReversalId: reversal("chargeback", "posted"), Succeeded: true})
	wantStatus(t, err, codes.FailedPrecondition, "VAL-4016")
	_, err = client.RecordPayback(ctx, &ledgerv1.RecordPaybackRequest{TenantId: uuid.NewString(), ReversalId: pending, Succeeded: true})
	wantStatus(t, err, codes.NotFound, "VAL-4003")
	_, err = client.RecordPayback(ctx, &ledgerv1.RecordPaybackRequest{TenantId: tenant, ReversalId: "x"})
	wantStatus(t, err, codes.InvalidArgument, "VAL-4000")
}

// TestLedgerService_ListClearingEntries (task 4.6): a rail's provider
// clearing lines in a window, client and system postings alike, with
// their references, paged; another rail or currency, and lines outside
// the window, aren't listed.
func TestLedgerService_ListClearingEntries(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	suspenseKES := &ledgerv1.AccountRef{Type: "suspense", Currency: "KES"}
	sandboxKES := &ledgerv1.AccountRef{Type: "provider_clearing", Rail: "sandbox", Currency: "KES"}

	notice1, notice2 := uuid.NewString(), uuid.NewString()
	direct := posting("topup", line(mpesaKES, "D", 150000), line(mainKES, "C", 150000))
	direct.ReferenceType, direct.ReferenceId = "collection_notice", notice1
	if _, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: direct}); err != nil {
		t.Fatal(err)
	}
	toSuspense := posting("topup", line(mpesaKES, "D", 50000), line(suspenseKES, "C", 50000))
	toSuspense.ReferenceType, toSuspense.ReferenceId = "collection_notice", notice2
	sys, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{Posting: toSuspense})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
		Posting: posting("topup", line(sandboxKES, "D", 999), line(mainKES, "C", 999))}); err != nil {
		t.Fatal(err)
	}

	from, to := time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix()
	req := &ledgerv1.ListClearingEntriesRequest{Rail: "mpesa_ke", Currency: "KES", PostedFromUnix: from, PostedToUnix: to}
	all, err := client.ListClearingEntries(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	got := all.GetEntries()
	if len(got) != 2 || all.GetNextAfterEntryId() != 0 {
		t.Fatalf("entries %+v next %d, want the two mpesa_ke lines", got, all.GetNextAfterEntryId())
	}
	if got[0].GetDirection() != "D" || got[0].GetAmountMinor() != 150000 || got[0].GetReferenceType() != "collection_notice" ||
		got[0].GetReferenceId() != notice1 || got[0].GetPostedAtUnix() < from || got[0].GetTransactionId() == "" {
		t.Fatalf("the client posting's line: %+v", got[0])
	}
	if got[1].GetReferenceId() != notice2 || got[1].GetTransactionId() != sys.GetTransactionId() || got[1].GetEntryId() <= got[0].GetEntryId() {
		t.Fatalf("the system posting's line: %+v", got[1])
	}

	req.Limit = 1
	page, err := client.ListClearingEntries(ctx, req)
	if err != nil || len(page.GetEntries()) != 1 || page.GetNextAfterEntryId() != got[0].GetEntryId() {
		t.Fatalf("first page: %+v %v", page, err)
	}
	req.AfterEntryId = page.GetNextAfterEntryId()
	page, err = client.ListClearingEntries(ctx, req)
	if err != nil || len(page.GetEntries()) != 1 || page.GetEntries()[0].GetReferenceId() != notice2 {
		t.Fatalf("second page: %+v %v", page, err)
	}

	for name, r := range map[string]*ledgerv1.ListClearingEntriesRequest{
		"another currency":  {Rail: "mpesa_ke", Currency: "UGX", PostedFromUnix: from, PostedToUnix: to},
		"another rail":      {Rail: "airtel_money_ke", Currency: "KES", PostedFromUnix: from, PostedToUnix: to},
		"an earlier window": {Rail: "mpesa_ke", Currency: "KES", PostedFromUnix: from - 7200, PostedToUnix: from},
	} {
		if res, err := client.ListClearingEntries(ctx, r); err != nil || len(res.GetEntries()) != 0 {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	for name, r := range map[string]*ledgerv1.ListClearingEntriesRequest{
		"no rail":          {Currency: "KES", PostedFromUnix: from, PostedToUnix: to},
		"an empty window":  {Rail: "mpesa_ke", Currency: "KES", PostedFromUnix: to, PostedToUnix: from},
		"too large a page": {Rail: "mpesa_ke", Currency: "KES", PostedFromUnix: from, PostedToUnix: to, Limit: 1001},
	} {
		if _, err := client.ListClearingEntries(ctx, r); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

// TestLedgerService_RateFor: messaging's rate lookup (task 7.6).
func TestLedgerService_RateFor(t *testing.T) {
	client, super := newClientWithDB(t)
	ctx := context.Background()
	if _, err := super.Exec(ctx, `
		INSERT INTO ledger.rate_cards (id, service_code, country_code, tokens_per_event, prices_include_tax, effective_from)
		VALUES ($1, 'sms', 'KE', 1, true, '2026-01-01'),
		       ($2, 'sms', 'KE', 1.5, true, '2026-01-01')`, uuid.New(), uuid.New()); err == nil {
		t.Fatal("two standard cards with one key were accepted (rate_cards_key)")
	}
	if _, err := super.Exec(ctx, `
		INSERT INTO ledger.rate_cards (id, service_code, country_code, operator_code, tokens_per_event, prices_include_tax, effective_from)
		VALUES ($1, 'sms', 'KE', NULL, 1, true, '2026-01-01'),
		       ($2, 'sms', 'KE', 'TELKOM_KE', 1.5, true, '2026-01-01')`, uuid.New(), uuid.New()); err != nil {
		t.Fatal(err)
	}
	tenant := uuid.NewString()
	at := now.Unix()

	r, err := client.RateFor(ctx, &ledgerv1.RateForRequest{TenantId: tenant, ServiceCode: "sms", CountryCode: "KE", OperatorCode: "SAFARICOM", Variant: "promotional", AtUnix: at})
	if err != nil || r.GetTokensPerEvent() != "1" || !r.GetPricesIncludeTax() || r.GetRateCardId() == "" {
		t.Fatalf("RateFor = %+v, %v", r, err)
	}
	r, err = client.RateFor(ctx, &ledgerv1.RateForRequest{TenantId: tenant, ServiceCode: "sms", CountryCode: "KE", OperatorCode: "TELKOM_KE", AtUnix: at})
	if err != nil || r.GetTokensPerEvent() != "1.5" {
		t.Fatalf("RateFor Telkom = %+v, %v", r, err)
	}

	_, err = client.RateFor(ctx, &ledgerv1.RateForRequest{TenantId: tenant, ServiceCode: "ussd", CountryCode: "KE", AtUnix: at})
	wantStatus(t, err, codes.NotFound, "BAL-4008")
	for name, req := range map[string]*ledgerv1.RateForRequest{
		"no tenant":     {ServiceCode: "sms", CountryCode: "KE", AtUnix: at},
		"no time":       {TenantId: tenant, ServiceCode: "sms", CountryCode: "KE"},
		"a bad variant": {TenantId: tenant, ServiceCode: "sms", CountryCode: "KE", Variant: "bulk", AtUnix: at},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := client.RateFor(ctx, req)
			wantStatus(t, err, codes.InvalidArgument, "VAL-4000")
		})
	}
}

// TestLedgerService_SandboxHoldShowsItsAutoBuy: a first sandbox hold is
// credited the month's XTS and buys its tokens through the starting
// auto-buy rule, and the response says what it bought (task 8.2b).
func TestLedgerService_SandboxHoldShowsItsAutoBuy(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	req := &ledgerv1.PlaceHoldRequest{
		TenantId: tenant, Account: &ledgerv1.AccountRef{Type: "service_wallet", ServiceCode: "sms", Currency: "XTS"},
		ReferenceType: "message", ReferenceId: uuid.NewString(), Tokens: "1", ExpiresAtUnix: now.Add(time.Hour).Unix(),
	}
	res, err := client.PlaceHold(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	b := res.GetAutoBuy()
	if b.GetTokens() != "1000" || b.GetCostMinor() != 80000 || b.GetLotId() == "" || b.GetTransactionId() == "" {
		t.Fatalf("auto-buy %+v", b)
	}
	again, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{
		TenantId: tenant, Account: req.GetAccount(), ReferenceType: "message", ReferenceId: uuid.NewString(), Tokens: "1", ExpiresAtUnix: req.GetExpiresAtUnix(),
	})
	if err != nil || again.GetAutoBuy() != nil {
		t.Fatalf("a hold that bought nothing reports %+v, %v", again.GetAutoBuy(), err)
	}
}

// TestLedgerService_HasLiveTopup: the go-live checklist's question (task
// 8.5) over gRPC.
func TestLedgerService_HasLiveTopup(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	ask := func() bool {
		t.Helper()
		got, err := client.HasLiveTopup(ctx, &ledgerv1.HasLiveTopupRequest{TenantId: tenant})
		if err != nil {
			t.Fatal(err)
		}
		return got.GetHas()
	}
	if ask() {
		t.Fatal("nothing posted, yet a top-up")
	}
	mpesa := &ledgerv1.AccountRef{Type: "provider_clearing", Rail: "mpesa_ke", Currency: "KES"}
	main := &ledgerv1.AccountRef{Type: "main_wallet", Currency: "KES"}
	if _, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant,
		Posting: posting("topup", line(mpesa, "D", 150000), line(main, "C", 150000))}); err != nil {
		t.Fatal(err)
	}
	if !ask() {
		t.Fatal("an M-Pesa top-up isn't one")
	}
	if _, err := client.HasLiveTopup(ctx, &ledgerv1.HasLiveTopupRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed tenant: %v", err)
	}
}

// TestLedgerService_InvoiceAndVoid: billing's issue and void over gRPC
// (task 9.6): the VAT line's tax code goes in and comes back, the void
// names what it reverses, and a malformed or refused void is
// INVALID_ARGUMENT or NOT_FOUND.
func TestLedgerService_InvoiceAndVoid(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	receivable := &ledgerv1.AccountRef{Type: "receivable", Currency: "KES"}
	revenue := &ledgerv1.AccountRef{Type: "revenue", ServiceCode: "shortcode", Currency: "KES"}
	vat := &ledgerv1.AccountRef{Type: "tax_payable", Currency: "KES"}
	lines := func(dr, cr string) []*ledgerv1.Line {
		return []*ledgerv1.Line{
			{Account: receivable, Direction: dr, AmountMinor: 116000},
			{Account: revenue, Direction: cr, AmountMinor: 100000},
			{Account: vat, Direction: cr, AmountMinor: 16000, TaxCode: "VAT"},
		}
	}
	issued, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: &ledgerv1.Posting{
		IdempotencyKey: "invoice:1", Type: "invoice", Description: "invoice", Lines: lines("D", "C")}})
	if err != nil {
		t.Fatal(err)
	}
	var taxed int
	for _, l := range issued.GetLines() {
		if l.GetTaxCode() == "VAT" {
			taxed++
		}
	}
	if taxed != 1 {
		t.Fatalf("%d lines answered with tax code VAT, want 1", taxed)
	}
	void := func(key, reverses, other string) error {
		tid := tenant
		if other != "" {
			tid = other
		}
		_, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tid, Posting: &ledgerv1.Posting{
			IdempotencyKey: key, Type: "reversal", Description: "void", ReversesTransactionId: reverses, Lines: lines("C", "D")}})
		return err
	}
	if err := void("void:bad", "not-a-uuid", ""); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed reverses ID: %v", err)
	}
	if err := void("void:other", issued.GetTransactionId(), uuid.NewString()); status.Code(err) != codes.NotFound {
		t.Fatalf("another client voiding it: %v", err)
	}
	if err := void("invoice_void:1", issued.GetTransactionId(), ""); err != nil {
		t.Fatalf("void: %v", err)
	}
	if err := void("void:again", issued.GetTransactionId(), ""); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a second void: %v", err)
	}
	bals, err := client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bals.GetAccounts() {
		if b.GetAccount().GetType() == "receivable" && b.GetBalanceMinor() != 0 {
			t.Fatalf("receivable %d after the void", b.GetBalanceMinor())
		}
	}
}

// TestLedgerService_WalletAlerts (task 11.7): the low-balance level, the
// wallet's alert on its balance, and a capture's outcome, over gRPC.
func TestLedgerService_WalletAlerts(t *testing.T) {
	client := newClient(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	if _, err := client.PostTransaction(ctx, &ledgerv1.PostTransactionRequest{TenantId: tenant, Posting: posting("topup", line(mpesaKES, "D", 8000), line(mainKES, "C", 8000))}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PurchaseTokens(ctx, &ledgerv1.PurchaseTokensRequest{TenantId: tenant, IdempotencyKey: uuid.NewString(), ServiceCode: "sms", Currency: "KES", Tokens: "100"}); err != nil {
		t.Fatal(err)
	}
	set, err := client.SetLowBalanceLevel(ctx, &ledgerv1.SetLowBalanceLevelRequest{TenantId: tenant, ServiceCode: "sms", Currency: "KES", LevelTokens: "150", SetBy: "system"})
	if err != nil || set.GetLevelTokens() != "150" || set.GetSetBy() != "system" || set.GetKept() || set.GetAlert() != "low_balance" {
		t.Fatalf("set: %+v, %v", set, err)
	}
	bals, err := client.GetBalances(ctx, &ledgerv1.GetBalancesRequest{TenantId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bals.GetAccounts() {
		switch b.GetAccount().GetType() {
		case "service_wallet":
			if b.GetAlert() != "low_balance" || b.GetLowBalanceLevel() != "150" {
				t.Fatalf("the wallet: %+v", b)
			}
		case "main_wallet":
			if b.GetAlert() != "" || b.GetLowBalanceLevel() != "" {
				t.Fatalf("a main wallet has no alert: %+v", b)
			}
		}
	}
	_, err = client.SetLowBalanceLevel(ctx, &ledgerv1.SetLowBalanceLevelRequest{TenantId: tenant, ServiceCode: "sms", Currency: "XTS", LevelTokens: "1", SetBy: "system"})
	wantStatus(t, err, codes.InvalidArgument, "VAL-4000")
	_, err = client.SetLowBalanceLevel(ctx, &ledgerv1.SetLowBalanceLevelRequest{TenantId: tenant, ServiceCode: "sms", Currency: "KES", LevelTokens: "x", SetBy: "system"})
	wantStatus(t, err, codes.InvalidArgument, "")

	ref := uuid.NewString()
	if _, err := client.PlaceHold(ctx, &ledgerv1.PlaceHoldRequest{TenantId: tenant, Account: smsKES, ReferenceType: "ussd_session", ReferenceId: ref,
		Tokens: "1", ExpiresAtUnix: now.Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	captured, err := client.CaptureHold(ctx, &ledgerv1.CaptureHoldRequest{TenantId: tenant, ReferenceType: "ussd_session", ReferenceId: ref, CapturedTokens: "1"})
	if err != nil || captured.GetOutcome() != "captured" || captured.GetUncollectedChargeId() != "" {
		t.Fatalf("capture: %+v, %v", captured, err)
	}
}

//go:build integration

package grpc_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
	accountsgrpc "github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/grpc"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	accountsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/accounts/v1"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/golive"
)

// newClient serves accounts' gRPC API over an in-memory listener,
// backed by a real app.Service on real Postgres.
func newClient(t *testing.T) (accountsv1.AccountsServiceClient, *app.Service, *vasdb.Pool) {
	t.Helper()
	return newClientWith(t, nil)
}

// newClientWith is newClient with a go-live source (task 8.5).
func newClientWith(t *testing.T, goLive *golive.Fake) (accountsv1.AccountsServiceClient, *app.Service, *vasdb.Pool) {
	t.Helper()
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/accounts"))
	pool, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=accounts,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ke, err := packs.Load("../../../packs/schema.json", "../../../packs/ke/pack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	deps := app.Deps{Pool: pool, Clock: testkit.NewClock(time.Now().UTC()), Packs: map[string]*packs.Pack{"KE": ke}}
	if goLive != nil {
		deps.GoLive = goLive
	}
	svc := app.New(deps)

	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	accountsgrpc.Register(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return accountsv1.NewAccountsServiceClient(conn), svc, pool
}

func TestCheckTenantAccess(t *testing.T) {
	client, svc, pool := newClient(t)
	ctx := context.Background()

	owner, removed, stranger, dev, viewer := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tenant, err := svc.CreateTenant(ctx, owner, domain.NewTenantInput{DisplayName: "Agency", CountryCode: "KE"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (tenant_id, user_id, role_id, status) VALUES ($1, $2, $3, 'removed')`,
		tenant.ID, removed, domain.BuiltinAdminRoleID); err != nil {
		t.Fatal(err)
	}
	for user, role := range map[uuid.UUID]uuid.UUID{dev: domain.BuiltinDeveloperRoleID, viewer: domain.BuiltinViewerRoleID} {
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (tenant_id, user_id, role_id, status) VALUES ($1, $2, $3, 'active')`,
			tenant.ID, user, role); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant.ID, To: domain.TierFinancial, Reason: "contract", ChangedBy: ptr(uuid.New())}); err != nil {
		t.Fatal(err)
	}
	if err := svc.MakeReseller(ctx, app.MakeResellerRequest{TenantID: tenant.ID, ChangedBy: uuid.New(), Reason: "agreement"}); err != nil {
		t.Fatal(err)
	}
	sub, err := svc.CreateSubAccount(ctx, owner, tenant.ID, app.SubAccountInput{DisplayName: "Client"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		user, tenant string
		permission   string
		want         codes.Code
	}{
		{"a Developer may manage credentials", dev.String(), tenant.ID.String(), "credentials:manage", codes.OK},
		{"a Viewer may read credentials", viewer.String(), tenant.ID.String(), "credentials:read", codes.OK},
		{"a Viewer may not manage credentials", viewer.String(), tenant.ID.String(), "credentials:manage", codes.PermissionDenied},
		{"a Viewer of the reseller may not manage the sub-account's", viewer.String(), sub.ID.String(), "credentials:manage", codes.PermissionDenied},
		{"a name outside the catalogue", owner.String(), tenant.ID.String(), "payouts:approve", codes.InvalidArgument},
		{"a stranger is still not found, whatever the permission", stranger.String(), tenant.ID.String(), "credentials:read", codes.NotFound},
		{"a member", owner.String(), tenant.ID.String(), "", codes.OK},
		{"a member of the reseller, for a sub-account", owner.String(), sub.ID.String(), "", codes.OK},
		{"a removed member", removed.String(), tenant.ID.String(), "", codes.NotFound},
		{"a stranger", stranger.String(), tenant.ID.String(), "", codes.NotFound},
		{"an unknown account", owner.String(), uuid.New().String(), "", codes.NotFound},
		{"a malformed user id", "not-a-uuid", tenant.ID.String(), "", codes.InvalidArgument},
		{"a malformed tenant id", owner.String(), "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.CheckTenantAccess(ctx, &accountsv1.CheckTenantAccessRequest{UserId: tc.user, TenantId: tc.tenant, Permission: tc.permission})
			if got := status.Code(err); got != tc.want {
				t.Fatalf("got %v (%v), want %v", got, err, tc.want)
			}
		})
	}

	// Task 4.3: access also tells the caller the account's country and
	// currency, a sub-account's being its reseller's.
	for name, id := range map[string]string{"the account": tenant.ID.String(), "its sub-account": sub.ID.String()} {
		resp, err := client.CheckTenantAccess(ctx, &accountsv1.CheckTenantAccessRequest{UserId: owner.String(), TenantId: id, Permission: "billing:read"})
		if err != nil || resp.GetCountryCode() != "KE" || resp.GetCurrency() != "KES" {
			t.Fatalf("%s: %v, %v; want KE and KES", name, resp, err)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestDescribeTenant_OverGRPC: the user-free description (task 7.4).
func TestDescribeTenant_OverGRPC(t *testing.T) {
	client, svc, _ := newClient(t)
	ctx := context.Background()
	owner := uuid.New()
	tenant, err := svc.CreateTenant(ctx, owner, domain.NewTenantInput{DisplayName: "Agency", CountryCode: "KE", BillingEmail: "billing@agency.example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant.ID, To: domain.TierStarter, Reason: "kyc", ChangedBy: &owner}); err != nil {
		t.Fatal(err)
	}
	got, err := client.DescribeTenant(ctx, &accountsv1.DescribeTenantRequest{TenantId: tenant.ID.String()})
	if err == nil && got.GetBillingEmail() != "billing@agency.example" {
		t.Fatalf("billing email %q (billing's profile, task 9.2)", got.GetBillingEmail())
	}
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCountryCode() != "KE" || got.GetCurrency() != "KES" || got.GetTimezone() != "Africa/Nairobi" ||
		got.GetStatus() != "active" || got.GetTier() != "starter" || len(got.GetTierCaps()) != 2 ||
		got.GetTierCaps()[0].GetPeriod() != "day" || got.GetTierCaps()[0].GetValue() != 500 {
		t.Fatalf("DescribeTenant = %+v", got)
	}
	if _, err := client.DescribeTenant(ctx, &accountsv1.DescribeTenantRequest{TenantId: uuid.NewString()}); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown account: %v", err)
	}
	if _, err := client.DescribeTenant(ctx, &accountsv1.DescribeTenantRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed ID: %v", err)
	}
}

// TestCheckGoLive_OverGRPC: identity's question before a live API client
// (task 8.5): complete, or what's missing; an unknown account NOT_FOUND;
// a source down UNAVAILABLE.
func TestCheckGoLive_OverGRPC(t *testing.T) {
	gl := golive.New()
	client, svc, _ := newClientWith(t, gl)
	ctx := context.Background()
	owner := uuid.New()
	tenant, err := svc.CreateTenant(ctx, owner, domain.NewTenantInput{DisplayName: "Agency", CountryCode: "KE"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.CheckGoLive(ctx, &accountsv1.CheckGoLiveRequest{TenantId: tenant.ID.String()})
	if err != nil || got.GetComplete() || strings.Join(got.GetMissing(), ",") != "kyc_tier,first_topup,callback_url" {
		t.Fatalf("a new account: %+v %v", got, err)
	}
	if err := svc.ChangeTier(ctx, app.ChangeTierRequest{TenantID: tenant.ID, To: domain.TierStarter, Reason: "kyc", ChangedBy: &owner}); err != nil {
		t.Fatal(err)
	}
	gl.ToppedUp(tenant.ID)
	gl.Verified(tenant.ID)
	if got, err = client.CheckGoLive(ctx, &accountsv1.CheckGoLiveRequest{TenantId: tenant.ID.String()}); err != nil || !got.GetComplete() || len(got.GetMissing()) != 0 {
		t.Fatalf("done: %+v %v", got, err)
	}
	if _, err := client.CheckGoLive(ctx, &accountsv1.CheckGoLiveRequest{TenantId: uuid.NewString()}); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown account: %v", err)
	}
	if _, err := client.CheckGoLive(ctx, &accountsv1.CheckGoLiveRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed ID: %v", err)
	}
	gl.FailWith(errors.New("the ledger is down"))
	if _, err := client.CheckGoLive(ctx, &accountsv1.CheckGoLiveRequest{TenantId: tenant.ID.String()}); status.Code(err) != codes.Unavailable {
		t.Fatalf("a source down: %v", err)
	}
}

// TestListDocuments_OverGRPC: applications' question at submission (task
// 10.2, data model §13): the named documents' types and statuses, never
// their content; another account's, an unknown one and a malformed ID
// are left out rather than told apart.
func TestListDocuments_OverGRPC(t *testing.T) {
	client, svc, pool := newClient(t)
	ctx := context.Background()
	owner := uuid.New()
	mine, err := svc.CreateTenant(ctx, owner, domain.NewTenantInput{DisplayName: "Agency", CountryCode: "KE"})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := svc.CreateTenant(ctx, uuid.New(), domain.NewTenantInput{DisplayName: "Other", CountryCode: "KE"})
	if err != nil {
		t.Fatal(err)
	}
	doc := func(tenant uuid.UUID, docType, status string) uuid.UUID {
		id := uuid.New()
		sum := sha256.Sum256(id[:])
		if _, err := pool.Exec(ctx, `INSERT INTO accounts.documents (id, tenant_id, type, storage_key, sha256, mime_type, size_bytes, status, uploaded_by)
			VALUES ($1, $2, $3, $4, $5, 'application/pdf', 10, $6, $7)`, id, tenant, docType, "k/"+id.String(), sum[:], status, owner); err != nil {
			t.Fatal(err)
		}
		return id
	}
	cert := doc(mine.ID, "incorporation_cert", "accepted")
	letter := doc(mine.ID, "authorisation_letter", "received")
	rejected := doc(mine.ID, "tax_certificate", "rejected")
	doc(mine.ID, "proof_of_address", "accepted") // not asked for
	other := doc(theirs.ID, "incorporation_cert", "accepted")

	got, err := client.ListDocuments(ctx, &accountsv1.ListDocumentsRequest{TenantId: mine.ID.String(),
		DocumentIds: []string{cert.String(), letter.String(), rejected.String(), other.String(), uuid.NewString()}})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*accountsv1.Document{}
	for _, d := range got.GetDocuments() {
		byID[d.GetId()] = d
	}
	want := map[uuid.UUID][2]string{
		cert: {"incorporation_cert", "accepted"}, letter: {"authorisation_letter", "received"}, rejected: {"tax_certificate", "rejected"},
	}
	if len(byID) != len(want) {
		t.Fatalf("got %d documents, want %d: %v", len(byID), len(want), got.GetDocuments())
	}
	for id, w := range want {
		d := byID[id.String()]
		if d == nil || d.GetType() != w[0] || d.GetStatus() != w[1] {
			t.Errorf("%s: %v, want %v", id, d, w)
		}
	}
	if _, err := client.ListDocuments(ctx, &accountsv1.ListDocumentsRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed account: %v", err)
	}
	if _, err := client.ListDocuments(ctx, &accountsv1.ListDocumentsRequest{TenantId: mine.ID.String(), DocumentIds: []string{"nope"}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed document ID: %v", err)
	}
	many := make([]string, 51)
	for i := range many {
		many[i] = uuid.NewString()
	}
	if _, err := client.ListDocuments(ctx, &accountsv1.ListDocumentsRequest{TenantId: mine.ID.String(), DocumentIds: many}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("51 IDs: %v", err)
	}
	empty, err := client.ListDocuments(ctx, &accountsv1.ListDocumentsRequest{TenantId: uuid.NewString(), DocumentIds: []string{cert.String()}})
	if err != nil || len(empty.GetDocuments()) != 0 {
		t.Fatalf("an unknown account: %v, %v", empty, err)
	}
}

// TestListTenantAdmins_OverGRPC (task 11.7): the account's active Admins
// only, for billing's wallet alert emails; an unknown account NOT_FOUND.
func TestListTenantAdmins_OverGRPC(t *testing.T) {
	client, svc, pool := newClient(t)
	ctx := context.Background()
	owner := uuid.New()
	tenant, err := svc.CreateTenant(ctx, owner, domain.NewTenantInput{DisplayName: "Agency", CountryCode: "KE"})
	if err != nil {
		t.Fatal(err)
	}
	second, invited, removed, viewer := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, m := range []struct {
		user   uuid.UUID
		role   uuid.UUID
		status string
	}{
		{second, domain.BuiltinAdminRoleID, "active"},
		{invited, domain.BuiltinAdminRoleID, "invited"},
		{removed, domain.BuiltinAdminRoleID, "removed"},
		{viewer, domain.BuiltinViewerRoleID, "active"},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO accounts.memberships (tenant_id, user_id, role_id, status) VALUES ($1, $2, $3, $4)`,
			tenant.ID, m.user, m.role, m.status); err != nil {
			t.Fatal(err)
		}
	}
	got, err := client.ListTenantAdmins(ctx, &accountsv1.ListTenantAdminsRequest{TenantId: tenant.ID.String()})
	if err != nil {
		t.Fatal(err)
	}
	ids := got.GetUserIds()
	slices.Sort(ids)
	want := []string{owner.String(), second.String()}
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Fatalf("admins %v, want %v", ids, want)
	}
	if _, err := client.ListTenantAdmins(ctx, &accountsv1.ListTenantAdminsRequest{TenantId: uuid.NewString()}); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown account: %v", err)
	}
	if _, err := client.ListTenantAdmins(ctx, &accountsv1.ListTenantAdminsRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a malformed ID: %v", err)
	}
}

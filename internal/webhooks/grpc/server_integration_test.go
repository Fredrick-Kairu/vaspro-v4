//go:build integration

package grpc_test

import (
	"context"
	"net"
	"testing"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	webhooksv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/webhooks/v1"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/app"
	webhooksgrpc "github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/grpc"
)

// TestHasVerifiedEndpoint_OverGRPC: accounts' question for the go-live
// checklist (task 8.5).
func TestHasVerifiedEndpoint_OverGRPC(t *testing.T) {
	ctx := context.Background()
	pg := testkit.StartPostgres(t, testkit.WithMigrations("../../../migrations/webhooks"))
	pool, err := vasdb.NewPool(ctx, pg.DSN()+"&search_path=webhooks,public")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lis := bufconn.Listen(1 << 20)
	srv := gogrpc.NewServer()
	webhooksgrpc.Register(srv, app.New(app.Deps{Pool: pool}), nil)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := webhooksv1.NewWebhooksServiceClient(conn)

	tenant := uuid.New()
	ask := func(env string) bool {
		t.Helper()
		got, err := client.HasVerifiedEndpoint(ctx, &webhooksv1.HasVerifiedEndpointRequest{TenantId: tenant.String(), Environment: env})
		if err != nil {
			t.Fatal(err)
		}
		return got.GetHas()
	}
	if ask("live") {
		t.Fatal("no endpoints, yet one")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO endpoints (id, tenant_id, url, status, verified_at, created_by)
		VALUES ($1, $2, 'https://hooks.example.com/x', 'active', now(), $3)`, uuid.New(), tenant, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if !ask("live") || ask("sandbox") {
		t.Fatal("a verified live endpoint, answered wrongly")
	}
	for name, req := range map[string]*webhooksv1.HasVerifiedEndpointRequest{
		"a malformed tenant":     {TenantId: "nope", Environment: "live"},
		"an unknown environment": {TenantId: tenant.String(), Environment: "test"},
	} {
		if _, err := client.HasVerifiedEndpoint(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

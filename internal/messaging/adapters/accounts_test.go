package adapters

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	accountsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/accounts/v1"
)

type stubAccounts struct {
	accountsv1.UnimplementedAccountsServiceServer
	known uuid.UUID
}

func (s *stubAccounts) CheckTenantAccess(_ context.Context, req *accountsv1.CheckTenantAccessRequest) (*accountsv1.CheckTenantAccessResponse, error) {
	switch {
	case req.GetTenantId() != s.known.String():
		return nil, status.Error(codes.NotFound, "no access")
	case req.GetPermission() == "messaging:manage":
		return nil, status.Error(codes.PermissionDenied, "no")
	case req.GetPermission() == "boom":
		return nil, status.Error(codes.Unavailable, "down")
	}
	return &accountsv1.CheckTenantAccessResponse{CountryCode: "KE", Currency: "KES"}, nil
}

func (s *stubAccounts) DescribeTenant(_ context.Context, req *accountsv1.DescribeTenantRequest) (*accountsv1.DescribeTenantResponse, error) {
	if req.GetTenantId() != s.known.String() {
		return nil, status.Error(codes.NotFound, "no such account")
	}
	return &accountsv1.DescribeTenantResponse{
		CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi", Status: "active", Tier: "starter",
		Services: map[string]string{"sms": "enabled", "ussd": "selected"},
		TierCaps: []*accountsv1.TierCap{{Metric: "sms_messages", Period: "day", Value: 500}},
	}, nil
}

func TestGRPCAccounts_DescribeTenant(t *testing.T) {
	known := uuid.New()
	lis := bufconn.Listen(1 << 20)
	g := gogrpc.NewServer()
	accountsv1.RegisterAccountsServiceServer(g, &stubAccounts{known: known})
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	a := NewGRPCAccounts(conn)
	t.Cleanup(func() { _ = a.Close() })

	p, err := a.DescribeTenant(context.Background(), known)
	if err != nil {
		t.Fatal(err)
	}
	if p.CountryCode != "KE" || p.Timezone != "Africa/Nairobi" || p.Tier != "starter" || !p.SMSEnabled() ||
		len(p.TierCaps) != 1 || p.TierCaps[0] != (TierCap{Metric: "sms_messages", Period: "day", Value: 500}) {
		t.Fatalf("DescribeTenant = %+v", p)
	}
	if _, err := a.DescribeTenant(context.Background(), uuid.New()); !errors.Is(err, ErrUnknownTenant) {
		t.Fatalf("an unknown account: %v", err)
	}

	user := uuid.New()
	if err := a.CheckAccess(context.Background(), user, known, "messaging:send"); err != nil {
		t.Fatalf("allowed: %v", err)
	}
	if err := a.CheckAccess(context.Background(), user, known, "messaging:manage"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("not allowed: %v", err)
	}
	if err := a.CheckAccess(context.Background(), user, uuid.New(), "messaging:send"); !errors.Is(err, ErrNoTenantAccess) {
		t.Fatalf("another account: %v", err)
	}
	if err := a.CheckAccess(context.Background(), user, known, "boom"); err == nil || errors.Is(err, ErrNoTenantAccess) || errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("accounts down must fail closed: %v", err)
	}
}

// TestTenantProfile_SMSEnabled: live sending needs an active account with
// SMS enabled.
func TestTenantProfile_SMSEnabled(t *testing.T) {
	cases := map[string]struct {
		p    TenantProfile
		want bool
	}{
		"active, enabled":     {TenantProfile{Status: "active", Services: map[string]string{"sms": "enabled"}}, true},
		"selected, locked":    {TenantProfile{Status: "active", Services: map[string]string{"sms": "selected"}}, false},
		"suspended service":   {TenantProfile{Status: "active", Services: map[string]string{"sms": "suspended"}}, false},
		"not selected":        {TenantProfile{Status: "active", Services: map[string]string{}}, false},
		"a suspended account": {TenantProfile{Status: "suspended", Services: map[string]string{"sms": "enabled"}}, false},
	}
	for name, tc := range cases {
		if got := tc.p.SMSEnabled(); got != tc.want {
			t.Errorf("%s: SMSEnabled = %v", name, got)
		}
	}
}

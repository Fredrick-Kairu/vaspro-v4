package adapters

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	contactsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/contacts/v1"
)

// recordingContacts answers every odd number allowed and every even one
// opted out, and records each request.
type recordingContacts struct {
	contactsv1.UnimplementedContactsServiceServer
	mu    sync.Mutex
	got   []*contactsv1.CheckConsentRequest
	short bool // answer one number too few
}

func (r *recordingContacts) CheckConsent(_ context.Context, req *contactsv1.CheckConsentRequest) (*contactsv1.CheckConsentResponse, error) {
	r.mu.Lock()
	r.got = append(r.got, req)
	r.mu.Unlock()
	out := &contactsv1.CheckConsentResponse{}
	for _, n := range req.GetNumbers() {
		last, _ := strconv.Atoi(n[len(n)-1:])
		a := &contactsv1.ConsentAnswer{Number: n, Allowed: last%2 == 1}
		if !a.Allowed {
			a.Reason = "opted_out"
		}
		out.Answers = append(out.Answers, a)
	}
	if r.short {
		out.Answers = out.Answers[1:]
	}
	return out, nil
}

func contactsClient(t *testing.T, srv *recordingContacts, batch int) *GRPCContacts {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := gogrpc.NewServer()
	contactsv1.RegisterContactsServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := gogrpc.NewClient("passthrough:///bufnet",
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	c := NewGRPCContacts(conn)
	c.batch = batch
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestGRPCContacts_CheckConsent: SMS and the purpose for the tenant,
// split into batches, answered in order.
func TestGRPCContacts_CheckConsent(t *testing.T) {
	srv := &recordingContacts{}
	c := contactsClient(t, srv, 3)
	tenant := uuid.New()
	numbers := []string{"+254700000001", "+254700000002", "+254700000003", "+254700000004", "+254700000005", "+254700000006", "+254700000007"}
	got, err := c.CheckConsent(context.Background(), tenant, "promotional", numbers)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(numbers) {
		t.Fatalf("%d answers for %d numbers", len(got), len(numbers))
	}
	for i, a := range got {
		odd := i%2 == 0 // numbers end 1, 2, 3 …
		if a.Number != numbers[i] || a.Allowed != odd || (!odd && a.Reason != "opted_out") {
			t.Errorf("answer %d = %+v", i, a)
		}
	}
	if len(srv.got) != 3 || len(srv.got[0].GetNumbers()) != 3 || len(srv.got[2].GetNumbers()) != 1 {
		t.Fatalf("calls %d, want batches of 3, 3 and 1", len(srv.got))
	}
	for _, req := range srv.got {
		if req.GetTenantId() != tenant.String() || req.GetChannel() != "sms" || req.GetPurpose() != "promotional" {
			t.Fatalf("request %+v", req)
		}
	}
	if NewGRPCContacts(nil).batch != 10_000 {
		t.Fatal("the default batch isn't contacts' 10,000")
	}
}

// TestGRPCContacts_ShortAnswer: an answer that doesn't match the numbers
// is an error, never a guess about which number it was.
func TestGRPCContacts_ShortAnswer(t *testing.T) {
	c := contactsClient(t, &recordingContacts{short: true}, 10)
	if _, err := c.CheckConsent(context.Background(), uuid.New(), "transactional", []string{"+254700000001", "+254700000002"}); err == nil {
		t.Fatal("a short answer was accepted")
	}
}

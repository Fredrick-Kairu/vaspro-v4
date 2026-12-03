package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/routers"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
)

// The gateway's side of ADR 0015 (task 8.1): a deprecated operation is
// answered as usual, with Deprecation and Sunset headers, and the call is
// recorded with its caller.

type fakeRecorder struct {
	mu    sync.Mutex
	calls []DeprecatedCall
}

func (f *fakeRecorder) RecordDeprecatedCall(_ context.Context, c DeprecatedCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func deprecationFixture(t *testing.T) ([]routers.Router, *fakeRecorder, clock.Clock) {
	t.Helper()
	_, routes, err := loadSpecAndRoutes("testdata/deprecated.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return []routers.Router{routes}, &fakeRecorder{}, clock.NewFake(time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC))
}

func TestDeprecation_HeadersAndRecord(t *testing.T) {
	routes, rec, clk := deprecationFixture(t)
	h := deprecated(routes, rec, clk)(okHandler())

	req := httptest.NewRequest(http.MethodGet, "/v1/things/tenants/t-1/old", nil)
	req.Header.Set("X-Vaspro-Client-Id", "client-1")
	req.Header.Set("X-Vaspro-Tenant-Id", "t-1")
	req.Header.Set("X-Vaspro-Environment", "sandbox")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: a deprecated operation still works", w.Code)
	}
	if got := w.Header().Get("Deprecation"); got != "@1799020800" { // 2027-01-04T00:00:00Z
		t.Errorf("Deprecation %q", got)
	}
	if got := w.Header().Get("Sunset"); got != "Mon, 05 Jul 2027 00:00:00 GMT" {
		t.Errorf("Sunset %q", got)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("%d calls recorded", len(rec.calls))
	}
	c := rec.calls[0]
	if c.OperationID != "getOldThing" || c.Route != "/v1/things/tenants/{tenantId}/old" || c.Method != "GET" ||
		c.ClientID != "client-1" || c.TenantID != "t-1" || c.Environment != "sandbox" ||
		c.Replacement != "getNewThing" || !c.CalledAt.Equal(clk.Now()) || c.SunsetAt.Format(time.DateOnly) != "2027-07-05" {
		t.Fatalf("recorded %+v", c)
	}
}

func TestDeprecation_ASessionCallerNamesTheUserAndThePathsAccount(t *testing.T) {
	routes, rec, clk := deprecationFixture(t)
	h := deprecated(routes, rec, clk)(okHandler())
	req := httptest.NewRequest(http.MethodGet, "/v1/things/tenants/t-2/old", nil)
	req.Header.Set("X-Vaspro-User-Id", "user-1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if len(rec.calls) != 1 || rec.calls[0].UserID != "user-1" || rec.calls[0].TenantID != "t-2" || rec.calls[0].Environment != "live" {
		t.Fatalf("recorded %+v", rec.calls)
	}
}

func TestDeprecation_OtherOperationsUntouched(t *testing.T) {
	routes, rec, clk := deprecationFixture(t)
	h := deprecated(routes, rec, clk)(okHandler())
	for _, p := range []string{"/v1/things/tenants/t-1/new", "/v1/unknown"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Header().Get("Deprecation") != "" || w.Header().Get("Sunset") != "" {
			t.Errorf("%s: deprecation headers on an operation that isn't deprecated", p)
		}
	}
	if len(rec.calls) != 0 {
		t.Fatalf("%d calls recorded", len(rec.calls))
	}
}

func TestDeprecation_NoRecorderStillSendsHeaders(t *testing.T) {
	routes, _, clk := deprecationFixture(t)
	w := httptest.NewRecorder()
	deprecated(routes, nil, clk)(okHandler()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/things/tenants/t-1/old", nil))
	if w.Header().Get("Sunset") == "" {
		t.Fatal("no Sunset without a recorder")
	}
}

func TestNotices_FromTheSpecs(t *testing.T) {
	routes, _, _ := deprecationFixture(t)
	_ = routes
	spec, _, err := loadSpecAndRoutes("testdata/deprecated.yaml")
	if err != nil {
		t.Fatal(err)
	}
	n, err := noticesFrom(spec)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(n)
	if len(n) != 1 || n[0].OperationID != "getOldThing" || n[0].Method != "GET" || n[0].Replacement != "getNewThing" ||
		n[0].DeprecatedAt != "2027-01-04" || n[0].SunsetAt != "2027-07-05" {
		t.Fatalf("notices %s", b)
	}
}

type fakePublisher struct {
	mu   sync.Mutex
	subj []string
	data [][]byte
}

func (f *fakePublisher) Publish(_ context.Context, subject string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subj, f.data = append(f.subj, subject), append(f.data, data)
	return nil
}

func (f *fakePublisher) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.data) }

// TestBusRecorder_PublishesValidEvents: each call becomes an
// api.deprecated_call that matches its schema; a full queue drops the
// call rather than waiting.
func TestBusRecorder_PublishesValidEvents(t *testing.T) {
	pub := &fakePublisher{}
	rec := NewBusRecorder(pub, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	at := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	call := DeprecatedCall{
		OperationID: "getOldThing", Method: "GET", Route: "/v1/things/tenants/{tenantId}/old",
		TenantID: "0192c3a1-7f00-7000-8000-0000000000a1", ClientID: "client-1", Environment: "sandbox",
		DeprecatedAt: time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), SunsetAt: time.Date(2027, 7, 5, 0, 0, 0, 0, time.UTC), CalledAt: at,
	}
	rec.RecordDeprecatedCall(context.Background(), call)
	rec.RecordDeprecatedCall(context.Background(), call) // the queue holds one: dropped, not blocking
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rec.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for pub.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if pub.count() != 1 || pub.subj[0] != DeprecatedCallSubject {
		t.Fatalf("published %d to %v", pub.count(), pub.subj)
	}
	var env events.Envelope
	if err := json.Unmarshal(pub.data[0], &env); err != nil {
		t.Fatal(err)
	}
	if env.Type != "api.deprecated_call" || env.TenantID.String() != call.TenantID {
		t.Fatalf("envelope %+v", env)
	}
	raw, err := os.ReadFile("../../docs/events/api.deprecated_call.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("s.json", doc); err != nil {
		t.Fatal(err)
	}
	sch, err := c.Compile("s.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := jsonschema.UnmarshalJSON(bytes.NewReader(env.Data))
	if err != nil {
		t.Fatal(err)
	}
	if err := sch.Validate(data); err != nil {
		t.Fatalf("the event doesn't match its schema: %v", err)
	}
}

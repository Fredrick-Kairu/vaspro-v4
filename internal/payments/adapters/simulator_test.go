package adapters_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

func keSandboxFile(t *testing.T) *packs.Sandbox {
	t.Helper()
	sb, err := packs.LoadSandbox("../../../packs/sandbox.schema.json", "../../../packs/ke/sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func nairobiLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// TestSTKSimulator_ScriptsEachDigit: a sandbox push answers by the
// whole amount's last digit (task 8.2c, OQ-37), with a callback Daraja's
// own parser reads.
func TestSTKSimulator_ScriptsEachDigit(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	sim := adapters.NewSTKSimulator(keSandboxFile(t), clock.NewFake(now), nairobiLoc(t))
	var got [][]byte
	sim.Deliver(func(_ context.Context, _ uuid.UUID, body []byte) error { got = append(got, body); return nil })
	ctx := context.Background()

	for amount, want := range map[int64]struct {
		callback bool
		code     int
	}{
		10000: {true, 0}, 10100: {true, 1}, 10200: {false, 0}, 10300: {true, 1032},
		10400: {true, 2001}, 10500: {true, 1037}, 10600: {true, 0}, 10900: {true, 0},
	} {
		got = nil
		resp, err := sim.STKPush(ctx, adapters.STKPushRequest{RailAccountID: uuid.New(), AmountMinor: amount, PhoneE164: "+254700000001", Sandbox: true})
		if err != nil {
			t.Fatalf("%d: %v", amount, err)
		}
		q, err := sim.STKQuery(ctx, uuid.Nil, resp.CheckoutRequestID)
		if err != nil {
			t.Fatal(err)
		}
		if !want.callback {
			if len(got) != 0 || !q.Pending {
				t.Fatalf("%d: no callback and pending, got %d callbacks and %+v", amount, len(got), q)
			}
			continue
		}
		if len(got) != 1 {
			t.Fatalf("%d: %d callbacks", amount, len(got))
		}
		r, err := adapters.ParseSTKCallback(got[0], nairobiLoc(t))
		if err != nil {
			t.Fatalf("%d: Daraja's parser refused the simulator's callback: %v", amount, err)
		}
		if r.ResultCode != want.code || r.CheckoutRequestID != resp.CheckoutRequestID || q.Pending || q.ResultCode != want.code {
			t.Fatalf("%d: callback %+v, query %+v; want code %d", amount, r, q, want.code)
		}
		if want.code == 0 && (r.AmountMinor != amount || r.Receipt == "" || r.PhoneE164 != "+254700000001" || !r.PaidAt.Equal(now)) {
			t.Fatalf("%d: a success %+v", amount, r)
		}
	}
}

func TestSTKSimulator_Refusals(t *testing.T) {
	sim := adapters.NewSTKSimulator(keSandboxFile(t), clock.NewFake(time.Now()), nairobiLoc(t))
	delivered := 0
	sim.Deliver(func(context.Context, uuid.UUID, []byte) error { delivered++; return nil })
	ctx := context.Background()
	if _, err := sim.STKPush(ctx, adapters.STKPushRequest{AmountMinor: 10000, PhoneE164: "+254700000001"}); !errors.Is(err, adapters.ErrWrongEnvironment) || !errors.Is(err, environment.ErrWrong) {
		t.Errorf("a live push: %v", err)
	}
	if _, err := sim.STKPush(ctx, adapters.STKPushRequest{AmountMinor: 10000, PhoneE164: "+254712000001", Sandbox: true}); !errors.Is(err, adapters.ErrInvalidRequest) {
		t.Errorf("a number outside the reserved block: %v", err)
	}
	if _, err := sim.STKPush(ctx, adapters.STKPushRequest{AmountMinor: 10050, PhoneE164: "+254700000001", Sandbox: true}); !errors.Is(err, adapters.ErrInvalidRequest) {
		t.Errorf("cents: %v", err)
	}
	if delivered != 0 {
		t.Fatalf("refusals delivered %d callbacks", delivered)
	}
}

// TestDaraja_RefusesSandboxPushes is the live side of the payments
// environment split (task 8.2a's isolation test names it): a sandbox
// push is refused before Daraja is called.
func TestDaraja_RefusesSandboxPushes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	d := adapters.NewDaraja(adapters.DarajaConfig{BaseURL: srv.URL, Location: nairobiLoc(t), Clock: clock.NewFake(time.Now())})
	_, err := d.STKPush(context.Background(), adapters.STKPushRequest{RailAccountID: uuid.New(), AmountMinor: 10000, PhoneE164: "+254700000001", Sandbox: true})
	if !errors.Is(err, adapters.ErrWrongEnvironment) || !errors.Is(err, environment.ErrWrong) {
		t.Fatalf("%v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("Daraja was called %d times", calls.Load())
	}
}

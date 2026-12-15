package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// neverCharged fails a test that charges.
type neverCharged struct{ t *testing.T }

func (n neverCharged) Hold(context.Context, adapters.LiveSession) (decimal.Decimal, error) {
	n.t.Fatal("a sandbox session was held")
	return decimal.Zero, nil
}

func (n neverCharged) Capture(context.Context, adapters.LiveSession) (string, error) {
	n.t.Fatal("a sandbox session was captured")
	return "", nil
}

// TestOpening_SandboxNeverCharged (task 11.7): a sandbox session starts
// with no hold and is never captured (11.8's simulator starts them; the
// gateway's route serves live codes only).
func TestOpening_SandboxNeverCharged(t *testing.T) {
	s := &Service{Charger: neverCharged{t}}
	ls := adapters.LiveSession{ID: uuid.New(), TenantID: uuid.New(), Environment: envSandbox, VersionID: nil}
	code := &store.UssdCode{Status: store.UssdCodeStatusActive, Environment: envSandbox}
	ap := &store.UssdApp{Mode: store.UssdAppModeCallback, Environment: envSandbox, ID: uuid.New(), Url: pgtype.Text{String: "https://client.example.com/u", Valid: true}}
	ev, err := s.opening(context.Background(), &ls, code, ap)
	if err != nil || ev != domain.EventHeld || ls.Held || ls.HoldTokens != "" {
		t.Fatalf("%s, %v, held %v %q", ev, err, ls.Held, ls.HoldTokens)
	}
}

// countingCaller counts what reaches a client's URL.
type countingCaller struct{ calls int }

func (c *countingCaller) Call(context.Context, adapters.AppRequest) (adapters.Answer, error) {
	c.calls++
	return adapters.Answer{}, nil
}

func (c *countingCaller) CallAPI(context.Context, adapters.AppRequest) (adapters.APIAnswer, error) {
	c.calls++
	return adapters.APIAnswer{}, nil
}

// TestNotPreview (task 11.8): a preview reaches no URL even at the call
// sites its menu never takes it to: the guard behind the placeholders.
func TestNotPreview(t *testing.T) {
	caller := &countingCaller{}
	s := &Service{Apps: caller}
	ls := adapters.LiveSession{ID: uuid.New(), Environment: envSandbox, Preview: true,
		App: &adapters.AppSnapshot{Environment: envSandbox, Mode: string(store.UssdAppModeExternal), URL: "https://client.example.com/u"}}
	if _, err := s.call(context.Background(), Step{}, ls, ls.App.URL, time.Second); err == nil {
		t.Fatal("a preview's call went through")
	}
	if _, err := s.callAPI(context.Background(), ls, ls.App.URL, "bal", nil, time.Now(), time.Second); err == nil {
		t.Fatal("a preview's api_call went through")
	}
	if caller.calls != 0 {
		t.Fatalf("%d calls", caller.calls)
	}
	ls.Preview = false
	if _, err := s.call(context.Background(), Step{}, ls, ls.App.URL, time.Second); err != nil || caller.calls != 1 {
		t.Fatalf("not a preview: %v, %d calls", err, caller.calls)
	}
}

package adapters_test

import (
	"errors"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
)

// TestCardProviders_RefuseTheOtherEnvironment: a real card provider
// takes live money only and the sandbox's fake sandbox money only (task
// 9.7b, 8.2a's rule), each refusal the shared environment error.
func TestCardProviders_RefuseTheOtherEnvironment(t *testing.T) {
	live, sandbox := cardprovider.New("paystack"), cardprovider.New("x").Sandbox()
	if err := adapters.CheckCardProvider(live, environment.Live); err != nil {
		t.Fatalf("a live provider for live money: %v", err)
	}
	if err := adapters.CheckCardProvider(sandbox, environment.Sandbox); err != nil {
		t.Fatalf("the fake for sandbox money: %v", err)
	}
	if err := adapters.CheckCardProvider(live, environment.Sandbox); !errors.Is(err, environment.ErrWrong) {
		t.Fatalf("a live provider for sandbox money: %v", err)
	}
	if err := adapters.CheckCardProvider(sandbox, environment.Live); !errors.Is(err, environment.ErrWrong) {
		t.Fatalf("the fake for live money: %v", err)
	}
	if err := adapters.CheckCardProvider(sandbox, ""); !errors.Is(err, environment.ErrWrong) {
		t.Fatalf("no environment: %v", err)
	}
}

// TestCardAdapters_ServeLiveOnly: DPO's, Pesapal's and Paystack's
// adapters take live money only; the registry's guard refuses each for
// sandbox money (task 9.7b-2, 8.2a's rule), before any call is made.
func TestCardAdapters_ServeLiveOnly(t *testing.T) {
	cfg := adapters.CardConfig{BaseURL: "http://127.0.0.1:1"}
	for _, p := range []adapters.CardProvider{adapters.NewPaystack(cfg), adapters.NewPesapal(cfg), adapters.NewDPO(cfg)} {
		if p.Environment() != environment.Live {
			t.Errorf("%s serves %s", p.Code(), p.Environment())
		}
		if err := adapters.CheckCardProvider(p, environment.Sandbox); !errors.Is(err, environment.ErrWrong) {
			t.Errorf("%s for sandbox money: %v", p.Code(), err)
		}
		if err := adapters.CheckCardProvider(p, environment.Live); err != nil {
			t.Errorf("%s for live money: %v", p.Code(), err)
		}
	}
}

package cardprovider_test

import (
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters/cardcontract"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/cardprovider"
)

// TestFake_PassesTheContract: the fake keeps the card port's contract,
// so tests that use it test what an adapter must do.
func TestFake_PassesTheContract(t *testing.T) {
	for name, f := range map[string]*cardprovider.Fake{
		"a live provider":             cardprovider.New("paystack"),
		"one that doesn't save cards": cardprovider.New("pesapal").WithoutSavedCards(),
		"the sandbox's":               cardprovider.New("x").Sandbox(),
	} {
		t.Run(name, func(t *testing.T) {
			cardcontract.Run(t, cardcontract.Subject{
				Provider: f,
				Pay:      func(_ *testing.T, ref string) { f.Pay(ref) },
				Webhook:  func(_ *testing.T, ref string) adapters.CardNotification { return f.Webhook(ref) },
				Signed:   true,
				Succeeds: 100000, Declines: 100100, Pending: 100200, Currency: "KES",
			})
		})
	}
}

//go:build integration && card_sandbox

package adapters_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
)

// The card providers' real sandboxes (task 9.7b-2), run nightly by
// .github/workflows/card-sandbox-nightly.yml and never on a PR. Each
// provider's test skips until its secrets exist. They check what can be
// checked without a payer: the credentials, a hosted payment created,
// and that payment read back as not yet paid. Capturing these exchanges
// is what turns the adapters from provisional to confirmed.

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// sandboxPayment creates a payment of 100.00 and reads it back pending.
func sandboxPayment(t *testing.T, p adapters.CardProvider) {
	t.Helper()
	ctx := context.Background()
	c, err := p.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{IntentID: uuid.New(), Reference: uuid.NewString(), AmountMinor: 10000,
		Currency: "KES", Description: "VASPRO sandbox check", ReturnURL: "https://example.com/vaspro/return",
		CallbackURL: "https://example.com/vaspro/notify", PayerEmail: envOr("CARD_SANDBOX_PAYER_EMAIL", "sandbox@example.com")})
	if err != nil || !strings.HasPrefix(c.RedirectURL, "https://") || c.ProviderReference == "" {
		t.Fatalf("checkout %+v, %v", c, err)
	}
	got, err := p.VerifyPayment(ctx, c.ProviderReference)
	if err != nil || got.Status != adapters.CardPending {
		t.Fatalf("an unpaid payment: %+v, %v", got, err)
	}
	t.Logf("%s: payment %s created and pending", p.Code(), c.ProviderReference)
}

func TestCardSandbox_Paystack(t *testing.T) {
	key := os.Getenv("PAYSTACK_SANDBOX_SECRET_KEY")
	if key == "" {
		t.Skip("PAYSTACK_SANDBOX_SECRET_KEY not set")
	}
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_paystack": {"secret_key": key}}}
	p := adapters.NewPaystack(adapters.CardConfig{BaseURL: envOr("PAYSTACK_SANDBOX_BASE_URL", "https://api.paystack.co"), Rail: "card_paystack", Credentials: src})
	if err := p.CheckCredentials(context.Background(), uuid.New()); err != nil {
		t.Fatalf("credentials: %v", err)
	}
	sandboxPayment(t, p)
}

func TestCardSandbox_Pesapal(t *testing.T) {
	key, secret := os.Getenv("PESAPAL_SANDBOX_CONSUMER_KEY"), os.Getenv("PESAPAL_SANDBOX_CONSUMER_SECRET")
	if key == "" || secret == "" {
		t.Skip("PESAPAL_SANDBOX_CONSUMER_KEY or _SECRET not set")
	}
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_pesapal": {"consumer_key": key, "consumer_secret": secret}}}
	p := adapters.NewPesapal(adapters.CardConfig{BaseURL: envOr("PESAPAL_SANDBOX_BASE_URL", "https://cybqa.pesapal.com/pesapalv3"), Rail: "card_pesapal", Credentials: src})
	if err := p.CheckCredentials(context.Background(), uuid.New()); err != nil {
		t.Fatalf("credentials: %v", err)
	}
	ipn, err := p.RegisterNotifications(context.Background(), uuid.New(), envOr("PESAPAL_SANDBOX_IPN_URL", "https://example.com/vaspro/ipn"))
	if err != nil {
		t.Fatalf("registering the IPN: %v", err)
	}
	src.creds["card_pesapal"]["ipn_id"] = ipn
	sandboxPayment(t, p)
}

func TestCardSandbox_DPO(t *testing.T) {
	company, service := os.Getenv("DPO_SANDBOX_COMPANY_TOKEN"), os.Getenv("DPO_SANDBOX_SERVICE_TYPE")
	if company == "" || service == "" {
		t.Skip("DPO_SANDBOX_COMPANY_TOKEN or _SERVICE_TYPE not set")
	}
	src := &staticCards{creds: map[string]adapters.CardCredentials{"card_dpo": {"company_token": company, "service_type": service}}}
	p := adapters.NewDPO(adapters.CardConfig{BaseURL: envOr("DPO_SANDBOX_BASE_URL", "https://secure.3gdirectpay.com"), Rail: "card_dpo", Credentials: src})
	if err := p.CheckCredentials(context.Background(), uuid.New()); err != nil {
		t.Fatalf("credentials: %v", err)
	}
	sandboxPayment(t, p)
}

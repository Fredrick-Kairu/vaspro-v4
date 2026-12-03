package domain_test

import (
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
)

// TestGoLive: the go-live checklist (task 8.5, OQ-42). Live credentials
// need the tier Starter or above, a real live top-up and a verified live
// webhook endpoint; the sender ID item is done on VASPRO's shared one.
func TestGoLive(t *testing.T) {
	cases := map[string]struct {
		in      domain.GoLiveFacts
		missing []string
	}{
		"everything done":            {domain.GoLiveFacts{Tier: domain.TierStarter, LiveTopup: true, LiveEndpoint: true}, nil},
		"a higher tier":              {domain.GoLiveFacts{Tier: "financial", LiveTopup: true, LiveEndpoint: true}, nil},
		"still in the sandbox":       {domain.GoLiveFacts{Tier: domain.TierSandbox, LiveTopup: true, LiveEndpoint: true}, []string{domain.GoLiveKYCTier}},
		"no top-up":                  {domain.GoLiveFacts{Tier: domain.TierStarter, LiveEndpoint: true}, []string{domain.GoLiveFirstTopup}},
		"no endpoint":                {domain.GoLiveFacts{Tier: domain.TierStarter, LiveTopup: true}, []string{domain.GoLiveCallbackURL}},
		"nothing":                    {domain.GoLiveFacts{Tier: domain.TierSandbox}, []string{domain.GoLiveKYCTier, domain.GoLiveFirstTopup, domain.GoLiveCallbackURL}},
		"an unknown tier fails safe": {domain.GoLiveFacts{Tier: "gold", LiveTopup: true, LiveEndpoint: true}, []string{domain.GoLiveKYCTier}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := domain.GoLive(c.in)
			if len(got.Items) != 4 {
				t.Fatalf("%d items, want 4", len(got.Items))
			}
			if got.Items[2].Key != domain.GoLiveSenderID || !got.Items[2].Done {
				t.Fatalf("the sender ID item %+v", got.Items[2])
			}
			missing := got.Missing()
			if len(missing) != len(c.missing) || got.Complete() != (len(c.missing) == 0) {
				t.Fatalf("missing %v, want %v (complete %v)", missing, c.missing, got.Complete())
			}
			for i := range missing {
				if missing[i] != c.missing[i] {
					t.Fatalf("missing %v, want %v", missing, c.missing)
				}
			}
		})
	}
}

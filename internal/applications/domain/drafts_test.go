package domain_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

var keForm = domain.Form{
	Networks:          []string{"SAFARICOM", "AIRTEL_KE", "TELKOM_KE", "EQUITEL"},
	RequiredDocuments: []string{"incorporation_cert", "authorisation_letter"},
}

func str(s string) *string { return &s }

func TestCheckDraft(t *testing.T) {
	doc1, doc2 := uuid.New(), uuid.New()
	ok := func(d domain.Draft) domain.Draft {
		t.Helper()
		got, err := domain.CheckDraft(d, keForm)
		if err != nil {
			t.Fatalf("%+v: %v", d, err)
		}
		return got
	}

	t.Run("a sender ID, tidied", func(t *testing.T) {
		got := ok(domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM", "AIRTEL_KE"}, Name: str("  ACME Ltd "),
			Purpose: "  Order alerts\n", DocumentIDs: []uuid.UUID{doc1, doc2, doc1}})
		if *got.Name != "ACME Ltd" || got.Purpose != "Order alerts" {
			t.Errorf("not trimmed: %q, %q", *got.Name, got.Purpose)
		}
		if !slices.Equal(got.Networks, []string{"AIRTEL_KE", "SAFARICOM"}) {
			t.Errorf("networks %v, want sorted", got.Networks)
		}
		if !slices.Equal(got.DocumentIDs, []uuid.UUID{doc1, doc2}) {
			t.Errorf("documents %v, want each once in order", got.DocumentIDs)
		}
	})
	t.Run("a code with a preference", func(t *testing.T) {
		got := ok(domain.Draft{Kind: shortcode, Networks: []string{"SAFARICOM"}, Preference: str(" something short "), Purpose: "Meter readings"})
		if *got.Preference != "something short" {
			t.Errorf("preference %q", *got.Preference)
		}
	})
	t.Run("a code with no preference", func(t *testing.T) {
		ok(domain.Draft{Kind: ussd, Networks: []string{"SAFARICOM"}, Purpose: "Balance checks"})
	})
	t.Run("a name of 11 with digits", func(t *testing.T) {
		ok(domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME 2026 K"), Purpose: "x"})
	})

	long := strings.Repeat("x", 1001)
	many := make([]uuid.UUID, 21)
	for i := range many {
		many[i] = uuid.New()
	}
	for _, c := range []struct {
		name string
		d    domain.Draft
	}{
		{"an unknown kind", domain.Draft{Kind: "keyword", Networks: []string{"SAFARICOM"}, Purpose: "x"}},
		{"no networks", domain.Draft{Kind: senderID, Name: str("ACME"), Purpose: "x"}},
		{"a network the form doesn't offer", domain.Draft{Kind: senderID, Networks: []string{"VODACOM"}, Name: str("ACME"), Purpose: "x"}},
		{"a network twice", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM", "SAFARICOM"}, Name: str("ACME"), Purpose: "x"}},
		{"a sender ID with no name", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Purpose: "x"}},
		{"a name of 12", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACMELIMITEDS"), Purpose: "x"}},
		{"a name of spaces", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("   "), Purpose: "x"}},
		{"a name of digits only", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("22067"), Purpose: "x"}},
		{"a name with a symbol", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME&CO"), Purpose: "x"}},
		{"a name with an accent", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("CAFÉ"), Purpose: "x"}},
		{"a sender ID with a preference", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME"), Preference: str("x"), Purpose: "x"}},
		{"a code with a name", domain.Draft{Kind: shortcode, Networks: []string{"SAFARICOM"}, Name: str("ACME"), Purpose: "x"}},
		{"a blank preference", domain.Draft{Kind: shortcode, Networks: []string{"SAFARICOM"}, Preference: str(" "), Purpose: "x"}},
		{"a preference of 201", domain.Draft{Kind: shortcode, Networks: []string{"SAFARICOM"}, Preference: str(strings.Repeat("x", 201)), Purpose: "x"}},
		{"no purpose", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME"), Purpose: "  "}},
		{"a purpose of 1001", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME"), Purpose: long}},
		{"21 documents", domain.Draft{Kind: senderID, Networks: []string{"SAFARICOM"}, Name: str("ACME"), Purpose: "x", DocumentIDs: many}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := domain.CheckDraft(c.d, keForm); !errors.Is(err, domain.ErrInvalidDraft) {
				t.Fatalf("got %v, want ErrInvalidDraft", err)
			}
		})
	}
}

// TestCheckDraft_TenNetworksAtMost isolates the cap with a form offering
// eleven.
func TestCheckDraft_TenNetworksAtMost(t *testing.T) {
	eleven := []string{"AA", "BB", "CC", "DD", "EE", "FF", "GG", "HH", "II", "JJ", "KK"}
	form := domain.Form{Networks: eleven}
	d := domain.Draft{Kind: senderID, Name: str("ACME"), Purpose: "x"}
	d.Networks = eleven[:10]
	if _, err := domain.CheckDraft(d, form); err != nil {
		t.Fatalf("ten: %v", err)
	}
	d.Networks = eleven
	if _, err := domain.CheckDraft(d, form); !errors.Is(err, domain.ErrInvalidDraft) {
		t.Fatalf("eleven: %v", err)
	}
}

func TestMissingDocuments(t *testing.T) {
	cases := []struct {
		name string
		docs []domain.DocumentStatus
		want []string
	}{
		{"both, accepted and received", []domain.DocumentStatus{{Type: "incorporation_cert", Status: "accepted"}, {Type: "authorisation_letter", Status: "received"}}, nil},
		{"none", nil, []string{"incorporation_cert", "authorisation_letter"}},
		{"one rejected", []domain.DocumentStatus{{Type: "incorporation_cert", Status: "accepted"}, {Type: "authorisation_letter", Status: "rejected"}}, []string{"authorisation_letter"}},
		{"one expired", []domain.DocumentStatus{{Type: "incorporation_cert", Status: "expired"}, {Type: "authorisation_letter", Status: "accepted"}}, []string{"incorporation_cert"}},
		{"a rejected copy beside a usable one", []domain.DocumentStatus{{Type: "incorporation_cert", Status: "rejected"}, {Type: "incorporation_cert", Status: "accepted"}, {Type: "authorisation_letter", Status: "accepted"}}, nil},
		{"other types don't count", []domain.DocumentStatus{{Type: "passport", Status: "accepted"}}, []string{"incorporation_cert", "authorisation_letter"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := domain.MissingDocuments(keForm.RequiredDocuments, c.docs); !slices.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestMayApply(t *testing.T) {
	for tier, want := range map[string]bool{"sandbox": false, "starter": false, "business": true, "financial": true, "": false, "gold": false} {
		if got := domain.MayApply(tier); got != want {
			t.Errorf("MayApply(%q) = %v, want %v", tier, got, want)
		}
	}
}

func TestReference(t *testing.T) {
	for n, want := range map[int64]string{1: "APP-000001", 42: "APP-000042", 999999: "APP-999999", 1234567: "APP-1234567"} {
		if got := domain.Reference(n); got != want {
			t.Errorf("Reference(%d) = %q, want %q", n, got, want)
		}
	}
}

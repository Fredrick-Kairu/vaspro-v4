package domain_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestPayLinkToken(t *testing.T) {
	tok, hash, err := domain.NewPayLinkToken(bytes.NewReader(bytes.Repeat([]byte{7}, 32)))
	if err != nil || len(tok) != 43 || len(hash) != 32 || !domain.ValidPayLinkToken(tok) {
		t.Fatalf("token %q (%d), hash %d bytes, %v", tok, len(tok), len(hash), err)
	}
	if again := domain.PayLinkHash(tok); !bytes.Equal(again, hash) {
		t.Fatal("the hash isn't the token's")
	}
	seen := map[string]bool{}
	for range 100 {
		tok, _, err := domain.NewPayLinkToken(nil)
		if err != nil || seen[tok] {
			t.Fatalf("token %q repeated or %v", tok, err)
		}
		seen[tok] = true
	}
	if _, _, err := domain.NewPayLinkToken(bytes.NewReader([]byte{1, 2})); err == nil {
		t.Fatal("a short random source made a token")
	}
	for _, bad := range []string{"", "short", tok + "A", strings.Repeat("!", 43), tok[:42] + "="} {
		if domain.ValidPayLinkToken(bad) {
			t.Errorf("ValidPayLinkToken(%q)", bad)
		}
	}
}

func TestPayLinkStateOf(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	live := domain.PayLinkFacts{LinkStatus: "active", ExpiresAt: now.Add(time.Hour), InvoiceStatus: "issued", Outstanding: 116000}
	for _, c := range []struct {
		name string
		edit func(f *domain.PayLinkFacts)
		want string
	}{
		{"live", func(*domain.PayLinkFacts) {}, "live"},
		{"partly paid still live", func(f *domain.PayLinkFacts) { f.InvoiceStatus = "partially_paid"; f.Outstanding = 1 }, "live"},
		{"overdue still live", func(f *domain.PayLinkFacts) { f.InvoiceStatus = "overdue" }, "live"},
		{"expired at its time", func(f *domain.PayLinkFacts) { f.ExpiresAt = now }, "expired"},
		{"a second before", func(f *domain.PayLinkFacts) { f.ExpiresAt = now.Add(time.Second) }, "live"},
		{"paid", func(f *domain.PayLinkFacts) { f.InvoiceStatus = "paid"; f.Outstanding = 0 }, "paid"},
		{"used", func(f *domain.PayLinkFacts) { f.LinkStatus = "used" }, "paid"},
		{"nothing owed after a credit note", func(f *domain.PayLinkFacts) { f.Outstanding = 0 }, "paid"},
		{"void", func(f *domain.PayLinkFacts) { f.InvoiceStatus = "void" }, "void"},
		{"void though expired", func(f *domain.PayLinkFacts) { f.InvoiceStatus = "void"; f.ExpiresAt = now }, "void"},
		{"revoked", func(f *domain.PayLinkFacts) { f.LinkStatus = "revoked" }, "revoked"},
		{"paid though expired", func(f *domain.PayLinkFacts) { f.Outstanding = 0; f.ExpiresAt = now }, "paid"},
	} {
		f := live
		c.edit(&f)
		if got := domain.PayLinkStateOf(f, now); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

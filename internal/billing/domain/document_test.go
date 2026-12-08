package domain_test

import (
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

func TestFormatAmount(t *testing.T) {
	for _, c := range []struct {
		minor int64
		exp   int
		want  string
	}{
		{0, 2, "0.00"},
		{5, 2, "0.05"},
		{116000, 2, "1,160.00"},
		{123456789, 2, "1,234,567.89"},
		{-35264, 2, "-352.64"},
		{100000000, 2, "1,000,000.00"},
		{1500, 0, "1,500"},
		{999, 0, "999"},
	} {
		if got := domain.FormatAmount(c.minor, c.exp); got != c.want {
			t.Errorf("FormatAmount(%d, %d) = %q, want %q", c.minor, c.exp, got, c.want)
		}
	}
}

func TestETIMSVerifyURL(t *testing.T) {
	got := domain.ETIMSVerifyURL("P051234567X", "00", "ABCD1234EFGH5678")
	if got != "https://etims.kra.go.ke/common/link/etims/receipt/indexEtimsReceiptData?Data=P051234567X00ABCD1234EFGH5678" {
		t.Fatalf("the verification link %q", got)
	}
}

func TestDocumentTitle(t *testing.T) {
	for _, c := range []struct {
		kind  string
		etims bool
		want  string
	}{
		{"invoice", true, "Tax invoice"},
		{"invoice", false, "Invoice"},
		{"credit_note", true, "Credit note"},
		{"credit_note", false, "Credit note"},
		{"topup_request", false, "Top-up request"},
	} {
		if got := domain.DocumentTitle(c.kind, c.etims); got != c.want {
			t.Errorf("%s etims=%v: %q, want %q", c.kind, c.etims, got, c.want)
		}
	}
}

func TestDueAt(t *testing.T) {
	nbo := nairobi(t)
	delivered := at(t, "2026-12-01T19:30:00Z") // 22:30 in Nairobi on 1 Dec
	due := domain.DueAt(delivered, 7, nbo)
	if want := at(t, "2026-12-08T19:30:00Z"); !due.Equal(want) {
		t.Fatalf("due %s, want seven days on, %s", due, want)
	}
	if got := due.In(nbo).Format("2006-01-02"); got != "2026-12-08" {
		t.Fatalf("due on %s in Nairobi", got)
	}
	if got := domain.DueAt(delivered, 0, nbo); !got.Equal(delivered) {
		t.Fatalf("no payment terms: due at delivery, got %s", got)
	}
}

func nairobi(t *testing.T) *time.Location {
	t.Helper()
	l, err := time.LoadLocation("Africa/Nairobi")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

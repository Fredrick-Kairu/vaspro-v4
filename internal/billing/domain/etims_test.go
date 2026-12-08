package domain_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
)

// TestETIMSTaxType: KRA's tax types by rate (provisional, from KRA's
// OSCU specification): B 16%, E 8%, C 0%; anything else refused.
func TestETIMSTaxType(t *testing.T) {
	for rate, want := range map[string]string{"0.16": "B", "0.1600": "B", "0.08": "E", "0": "C", "0.0000": "C"} {
		if got, err := domain.ETIMSTaxType(rate); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %s", rate, got, err, want)
		}
	}
	for _, bad := range []string{"0.15", "", "16", "abc"} {
		if _, err := domain.ETIMSTaxType(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestETIMSLines: a document's lines as eTIMS items: each its pack item
// code, its tax type, the amount with VAT as KRA's taxable amount; a
// line whose revenue code has no item code stops it (data model §6).
func TestETIMSLines(t *testing.T) {
	codes := map[string]string{"ussd": "KE2NTX0000001", "plan": "KE2NTX0000002"}
	code := func(r string) (string, bool) { c, ok := codes[r]; return c, ok }
	got, err := domain.ETIMSLines([]domain.ETIMSLineIn{
		{Description: "*384*7# rental, December", RevenueCode: "ussd", NetMinor: 100000, TaxMinor: 16000, TaxRate: "0.1600"},
		{Description: "Gold plan", RevenueCode: "plan", NetMinor: 5000, TaxMinor: 800, TaxRate: "0.16"},
	}, code)
	want := []domain.ETIMSLine{
		{Seq: 1, ItemCode: "KE2NTX0000001", Name: "*384*7# rental, December", TaxType: "B", TaxableMinor: 116000, TaxMinor: 16000},
		{Seq: 2, ItemCode: "KE2NTX0000002", Name: "Gold plan", TaxType: "B", TaxableMinor: 5800, TaxMinor: 800},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n got %+v, %v\nwant %+v", got, err, want)
	}
	if _, err := domain.ETIMSLines([]domain.ETIMSLineIn{{RevenueCode: "sms", NetMinor: 1, TaxRate: "0.16"}}, code); !errors.Is(err, domain.ErrNoItemCode) {
		t.Fatalf("no item code: %v", err)
	}
	if _, err := domain.ETIMSLines(nil, code); err == nil {
		t.Fatal("no lines accepted")
	}
	if _, err := domain.ETIMSLines([]domain.ETIMSLineIn{{RevenueCode: "ussd", NetMinor: 1, TaxRate: "0.15"}}, code); err == nil {
		t.Fatal("an unknown rate accepted")
	}
	long := make([]byte, 300)
	for i := range long {
		long[i] = 'a'
	}
	if got, _ := domain.ETIMSLines([]domain.ETIMSLineIn{{Description: string(long), RevenueCode: "ussd", NetMinor: 1, TaxRate: "0.16"}}, code); len(got[0].Name) != 200 {
		t.Fatalf("a name of %d characters", len(got[0].Name))
	}
}

// TestETIMSRetry: a submission KRA didn't answer is tried again after 1,
// 5 and 15 minutes, then hourly, and given up 24 hours after the first
// attempt (your answers of 7 Dec).
func TestETIMSRetry(t *testing.T) {
	first := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		attempts int
		now      time.Time
		next     time.Time
		giveUp   bool
	}{
		{1, first, first.Add(time.Minute), false},
		{2, first.Add(time.Minute), first.Add(6 * time.Minute), false},
		{3, first.Add(6 * time.Minute), first.Add(21 * time.Minute), false},
		{4, first.Add(21 * time.Minute), first.Add(81 * time.Minute), false},
		{9, first.Add(5 * time.Hour), first.Add(6 * time.Hour), false},
		{30, first.Add(24*time.Hour - time.Second), first.Add(25*time.Hour - time.Second), false},
		{31, first.Add(24 * time.Hour), time.Time{}, true},
	} {
		next, giveUp := domain.ETIMSRetry(first, c.now, c.attempts)
		if !next.Equal(c.next) || giveUp != c.giveUp {
			t.Errorf("after %d attempts at %v: %v %v; want %v %v", c.attempts, c.now.Sub(first), next, giveUp, c.next, c.giveUp)
		}
	}
}

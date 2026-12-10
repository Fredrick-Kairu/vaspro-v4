package domain_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
)

// TestChecklistLeft: the required documents not yet verified, in the
// pack's order; a line checked but not verified is still left (OQ-56).
func TestChecklistLeft(t *testing.T) {
	req := []string{"incorporation_cert", "authorisation_letter"}
	for _, c := range []struct {
		name  string
		lines map[string]bool
		want  string
	}{
		{"none checked", nil, "[incorporation_cert authorisation_letter]"},
		{"one verified", map[string]bool{"incorporation_cert": true}, "[authorisation_letter]"},
		{"one not verified", map[string]bool{"incorporation_cert": true, "authorisation_letter": false}, "[authorisation_letter]"},
		{"all verified", map[string]bool{"incorporation_cert": true, "authorisation_letter": true}, "[]"},
		{"a line for a type no longer required", map[string]bool{"incorporation_cert": true, "authorisation_letter": true, "tax_certificate": false}, "[]"},
	} {
		if got := fmt.Sprint(domain.ChecklistLeft(req, c.lines)); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// TestParseBatchResults: the operator's results CSV (OQ-56), header
// first, each row approved (an optional reference) or rejected (a
// reason).
func TestParseBatchResults(t *testing.T) {
	good := "reference,network,result,operator_reference,reason\r\n" +
		"APP-000042,SAFARICOM,approved,SAF-2026-00042,\n" +
		" APP-000043 , SAFARICOM ,Rejected,,The name is already registered.\n" +
		"APP-000044,AIRTEL_KE,approved,,\n" +
		"\n"
	rows, err := domain.ParseBatchResults(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.BatchResult{
		{Number: 42, Network: "SAFARICOM", Approved: true, MNOReference: "SAF-2026-00042"},
		{Number: 43, Network: "SAFARICOM", Approved: false, Reason: "The name is already registered."},
		{Number: 44, Network: "AIRTEL_KE", Approved: true},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", rows, want)
	}
	if rows, err := domain.ParseBatchResults(strings.NewReader("\ufeff" + good)); err != nil || len(rows) != 3 {
		t.Fatalf("with a byte-order mark: %v, %d", err, len(rows))
	}
	for name, in := range map[string]string{
		"empty":                      "",
		"another header":             "ref,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved,,\n",
		"no rows":                    "reference,network,result,operator_reference,reason\n",
		"a bad reference":            "reference,network,result,operator_reference,reason\nAPP-42,SAFARICOM,approved,,\n",
		"a bad network":              "reference,network,result,operator_reference,reason\nAPP-000042,safaricom,approved,,\n",
		"an unknown result":          "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,pending,,\n",
		"a rejection with no reason": "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,rejected,,\n",
		"a reference over 100":       "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved," + strings.Repeat("x", 101) + ",\n",
		"a reason over 500":          "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,rejected,," + strings.Repeat("x", 501) + "\n",
		"a row too short":            "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved\n",
		"one network twice":          "reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved,,\nAPP-000042,SAFARICOM,rejected,,No\n",
		"over 500 rows":              "reference,network,result,operator_reference,reason\n" + strings.Repeat("APP-000042,SAFARICOM,approved,,\n", 501),
	} {
		_, err := domain.ParseBatchResults(strings.NewReader(in))
		if !errors.Is(err, domain.ErrBadResults) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The row's number is in the error, for the operator's file.
	_, err = domain.ParseBatchResults(strings.NewReader("reference,network,result,operator_reference,reason\nAPP-000042,SAFARICOM,approved,,\nAPP-000043,SAFARICOM,maybe,,\n"))
	if err == nil || !strings.Contains(err.Error(), "row 3") {
		t.Fatalf("no row number: %v", err)
	}
}

// TestCSVCell: a cell a spreadsheet would run as a formula is written
// as text (a leading apostrophe), as contacts' error reports do.
func TestCSVCell(t *testing.T) {
	for in, want := range map[string]string{
		"Order alerts": "Order alerts", "=1+1": "'=1+1", "+254700000001": "'+254700000001", "-x": "'-x", "@SUM(A1)": "'@SUM(A1)",
		"\tx": "'\tx", "\rx": "'\rx", "": "",
	} {
		if got := domain.CSVCell(in); got != want {
			t.Errorf("CSVCell(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestParseReference: a reference back to its ticket's number.
func TestParseReference(t *testing.T) {
	for ref, want := range map[string]int64{"APP-000042": 42, "APP-1234567": 1234567} {
		if n, ok := domain.ParseReference(ref); !ok || n != want || domain.Reference(n) != ref {
			t.Errorf("%s: %d %v", ref, n, ok)
		}
	}
	for _, bad := range []string{"", "APP-42", "app-000042", "APP-000000", "APP-00004x", " APP-000042"} {
		if _, ok := domain.ParseReference(bad); ok {
			t.Errorf("%q read", bad)
		}
	}
}

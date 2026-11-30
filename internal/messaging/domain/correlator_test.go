package domain_test

import (
	"errors"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

func TestParseCorrelator(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		want   int64
		legacy bool
		portal bool
	}{
		{"v4's first", "100000000000000", 100_000_000_000_000, false, false},
		{"a v4 correlator", "100000000004217", 100_000_000_004_217, false, false},
		{"v4's last, 16 digits", "9999999999999999", 9_999_999_999_999_999, false, false},
		{"a v3 outbox_id", "5470000001", 5_470_000_001, true, false},
		{"v3's smallest", "1", 1, true, false},
		{"v3's range ends at 10^13", "10000000000000", 10_000_000_000_000, true, false},
		{"a v3 portal batch", "PRTAL#1000001", 1_000_001, true, true},
		{"a portal batch of 16 characters", "PRTAL#1234567890", 1_234_567_890, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := domain.ParseCorrelator(tc.in)
			if err != nil {
				t.Fatalf("ParseCorrelator(%q): %v", tc.in, err)
			}
			if c.Int64() != tc.want || c.Legacy() != tc.legacy || c.PortalBatch() != tc.portal {
				t.Fatalf("ParseCorrelator(%q) = %d legacy=%v portal=%v, want %d legacy=%v portal=%v",
					tc.in, c.Int64(), c.Legacy(), c.PortalBatch(), tc.want, tc.legacy, tc.portal)
			}
			if got := c.String(); got != tc.in {
				t.Fatalf("String() = %q, want %q back", got, tc.in)
			}
		})
	}
}

func TestParseCorrelator_Refusals(t *testing.T) {
	cases := []struct{ name, in string }{
		{"empty", ""},
		{"zero", "0"},
		{"between v3's and v4's ranges", "10000000000001"},
		{"just below v4's first", "99999999999999"},
		{"17 digits", "10000000000000000"},
		{"past int64", "99999999999999999999"},
		{"a leading zero", "0100000000000000"},
		{"a plus sign", "+100000000000000"},
		{"a minus sign", "-5470000001"},
		{"spaces around", " 5470000001 "},
		{"a space inside", "5470 000001"},
		{"letters", "54700000a1"},
		{"hex", "0x5470000001"},
		{"an exponent", "1e14"},
		{"a decimal point", "5470000001.0"},
		{"Arabic-Indic digits", "٥٤٧٠٠٠٠٠٠١"},
		{"full-width digits", "５４７００００００１"},
		{"a UUID", "0193a5f2-7c1e-7b3a-9f00-4c2d8e1a6b55"},
		{"PRTAL# alone", "PRTAL#"},
		{"PRTAL# with zero", "PRTAL#0"},
		{"PRTAL# with a leading zero", "PRTAL#01"},
		{"PRTAL# with letters", "PRTAL#12a"},
		{"PRTAL# with a sign", "PRTAL#-1"},
		{"PRTAL# past int64", "PRTAL#99999999999999999999"},
		{"lower-case prtal#", "prtal#1000001"},
		{"another prefix", "PORTAL#1000001"},
		{"PRTAL without #", "PRTAL1000001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if c, err := domain.ParseCorrelator(tc.in); !errors.Is(err, domain.ErrInvalidCorrelator) {
				t.Fatalf("ParseCorrelator(%q) = %v, %v; want ErrInvalidCorrelator", tc.in, c, err)
			}
		})
	}
}

func TestNewCorrelator_OnlyV4sRange(t *testing.T) {
	cases := []struct {
		name string
		n    int64
		ok   bool
	}{
		{"the first", 100_000_000_000_000, true},
		{"the last", 9_999_999_999_999_999, true},
		{"just below", 99_999_999_999_999, false},
		{"just above", 10_000_000_000_000_000, false},
		{"a v3 outbox_id", 5_470_000_001, false},
		{"zero", 0, false},
		{"negative", -100_000_000_000_000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := domain.NewCorrelator(tc.n)
			if !tc.ok {
				if !errors.Is(err, domain.ErrInvalidCorrelator) {
					t.Fatalf("NewCorrelator(%d) = %v, %v; want ErrInvalidCorrelator", tc.n, c, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewCorrelator(%d): %v", tc.n, err)
			}
			if c.Int64() != tc.n || c.Legacy() || c.PortalBatch() {
				t.Fatalf("NewCorrelator(%d) = %d legacy=%v portal=%v", tc.n, c.Int64(), c.Legacy(), c.PortalBatch())
			}
		})
	}
}

// TestCorrelator_StringIsDecimal: on the wire a v4 correlator is always
// a decimal string, never a number or a UUID (ADR 0014).
func TestCorrelator_StringIsDecimal(t *testing.T) {
	c, err := domain.NewCorrelator(100_000_000_000_042)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.String(); got != "100000000000042" {
		t.Fatalf("String() = %q", got)
	}
}

func FuzzParseCorrelator(f *testing.F) {
	for _, s := range []string{"100000000000000", "5470000001", "PRTAL#1000001", "", "0", "PRTAL#", "+1", "٥"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := domain.ParseCorrelator(s)
		if err != nil {
			return
		}
		if c.String() != s {
			t.Fatalf("ParseCorrelator(%q).String() = %q: a valid correlator must round-trip", s, c.String())
		}
		if again, err := domain.ParseCorrelator(c.String()); err != nil || again != c {
			t.Fatalf("parsing %q again: %v, %v", c.String(), again, err)
		}
	})
}

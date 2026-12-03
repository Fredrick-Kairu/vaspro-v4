package msisdn_test

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
)

// TestEmbeddedTableIsTheReference: the embedded copy is exactly
// docs/reference/v3/ke-routes/ke-number-prefixes.v3.json. Replace both
// together (the CA-checked plan will).
func TestEmbeddedTableIsTheReference(t *testing.T) {
	ref, err := os.ReadFile("../../docs/reference/v3/ke-routes/ke-number-prefixes.v3.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ref, msisdn.KEPrefixTable()) {
		t.Fatal("internal/msisdn/data/ke-number-prefixes.v3.json differs from docs/reference/v3/ke-routes/ke-number-prefixes.v3.json")
	}
}

// TestLookupKE: one number per rule of v3's table, longest prefix first.
func TestLookupKE(t *testing.T) {
	cases := []struct {
		name, in, want string
		network        msisdn.Network
	}{
		// The overrides.
		{"0757 is Safaricom, not Airtel's 075", "254757000001", "254757000001", "SAFARICOM"},
		{"0758 is Safaricom", "254758000001", "254758000001", "SAFARICOM"},
		{"0759 is Safaricom", "254759000001", "254759000001", "SAFARICOM"},
		{"0768 is Safaricom, not Equitel's 076", "254768000001", "254768000001", "SAFARICOM"},
		{"0769 is Safaricom", "254769000001", "254769000001", "SAFARICOM"},
		{"0762 is Airtel, not Equitel's 076", "254762000001", "254762000001", "AIRTEL_KE"},
		// Two-digit rules.
		{"070 Safaricom", "254700000001", "254700000001", "SAFARICOM"},
		{"071 Safaricom", "254710000001", "254710000001", "SAFARICOM"},
		{"072 Safaricom", "254720000001", "254720000001", "SAFARICOM"},
		{"074 Safaricom", "254740000001", "254740000001", "SAFARICOM"},
		{"079 Safaricom", "254790000001", "254790000001", "SAFARICOM"},
		{"011 Safaricom", "254110000001", "254110000001", "SAFARICOM"},
		{"012 Safaricom", "254120000001", "254120000001", "SAFARICOM"},
		{"073 Airtel", "254730000001", "254730000001", "AIRTEL_KE"},
		{"075 (other than 757-9) Airtel", "254750000001", "254750000001", "AIRTEL_KE"},
		{"078 Airtel", "254780000001", "254780000001", "AIRTEL_KE"},
		{"010 Airtel", "254100000001", "254100000001", "AIRTEL_KE"},
		{"077 Telkom", "254770000001", "254770000001", "TELKOM_KE"},
		{"020 Telkom, as v3 has it", "254200000001", "254200000001", "TELKOM_KE"},
		{"076 (other than 762, 768-9) Equitel", "254763000001", "254763000001", "EQUITEL"},
		// Spellings normalised to 12 digits.
		{"with +", "+254712000001", "254712000001", "SAFARICOM"},
		{"local with 0", "0712000001", "254712000001", "SAFARICOM"},
		{"local 01 with 0", "0110000001", "254110000001", "SAFARICOM"},
		{"without the trunk 0", "712000001", "254712000001", "SAFARICOM"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, network, err := msisdn.LookupKE(tc.in)
			if err != nil {
				t.Fatalf("LookupKE(%q): %v", tc.in, err)
			}
			if got != tc.want || network != tc.network {
				t.Fatalf("LookupKE(%q) = %s %s, want %s %s", tc.in, got, network, tc.want, tc.network)
			}
		})
	}
}

func TestLookupKE_Refusals(t *testing.T) {
	cases := []struct {
		name, in string
		err      error
	}{
		// 2542 is a valid start in v3, but only 25420 has a network: the
		// rest is UNKNOWN, refused rather than sent through v3's INFNAT.
		{"2542 other than 20 is UNKNOWN", "254210000001", msisdn.ErrUnknownNetwork},
		{"2541 other than 10-12 is UNKNOWN", "254130000001", msisdn.ErrUnknownNetwork},
		{"11 digits", "25471200000", msisdn.ErrInvalid},
		{"13 digits", "2547120000011", msisdn.ErrInvalid},
		{"+ and 13 digits", "+2547120000011", msisdn.ErrInvalid},
		{"+ and 11 digits", "+25471200000", msisdn.ErrInvalid},
		{"local, 9 digits after 0", "071200000", msisdn.ErrInvalid},
		{"2543 isn't a Kenyan mobile start", "254312000001", msisdn.ErrInvalid},
		{"2540", "254012000001", msisdn.ErrInvalid},
		{"another country", "255712000001", msisdn.ErrInvalid},
		{"+ another country", "+447700900001", msisdn.ErrInvalid},
		{"00254", "00254712000001", msisdn.ErrInvalid},
		{"empty", "", msisdn.ErrInvalid},
		{"letters", "25471200000a", msisdn.ErrInvalid},
		{"spaces", "254 712 000001", msisdn.ErrInvalid},
		{"a sign inside", "254-712000001", msisdn.ErrInvalid},
		{"Arabic-Indic digits", "٢٥٤٧١٢٠٠٠٠٠١", msisdn.ErrInvalid},
		{"a lone +", "+", msisdn.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, network, err := msisdn.LookupKE(tc.in)
			if tc.err == nil {
				if err != nil {
					t.Fatalf("LookupKE(%q): %v", tc.in, err)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("LookupKE(%q) = %q %q %v, want %v", tc.in, got, network, err, tc.err)
			}
		})
	}
}

// TestKENetworks lists the networks the table can give, for routing's
// cross-check.
func TestKENetworks(t *testing.T) {
	got, err := msisdn.KENetworks()
	if err != nil {
		t.Fatal(err)
	}
	want := []msisdn.Network{"AIRTEL_KE", "EQUITEL", "SAFARICOM", "TELKOM_KE"}
	if len(got) != len(want) {
		t.Fatalf("KENetworks() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("KENetworks() = %v, want %v", got, want)
		}
	}
}

func FuzzLookupKE(f *testing.F) {
	for _, s := range []string{"254712000001", "+254712000001", "0712000001", "712000001", "", "254", "+"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, network, err := msisdn.LookupKE(s)
		if err != nil {
			return
		}
		if len(got) != 12 || got[:3] != "254" || network == "" || network == msisdn.Unknown {
			t.Fatalf("LookupKE(%q) = %q %q", s, got, network)
		}
		again, n2, err := msisdn.LookupKE(got)
		if err != nil || again != got || n2 != network {
			t.Fatalf("not stable: %q → %q %q → %q %q %v", s, got, network, again, n2, err)
		}
	})
}

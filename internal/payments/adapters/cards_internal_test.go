package adapters

import "testing"

// TestDecimalAmounts: minor units to the decimal text Pesapal and DPO
// take, and back, never through a float (task 9.7b-2).
func TestDecimalAmounts(t *testing.T) {
	for _, c := range []struct {
		minor    int64
		currency string
		text     string
	}{
		{104500, "KES", "1045.00"}, {1, "KES", "0.01"}, {5, "KES", "0.05"}, {0, "KES", "0.00"},
		{35064, "KES", "350.64"}, {9007199254740993, "KES", "90071992547409.93"}, {15000, "UGX", "15000"},
	} {
		got, err := decimalAmount(c.minor, c.currency)
		if err != nil || got != c.text {
			t.Errorf("decimalAmount(%d, %s) = %q, %v; want %q", c.minor, c.currency, got, err, c.text)
		}
		back, err := minorAmount(c.text, c.currency)
		if err != nil || back != c.minor {
			t.Errorf("minorAmount(%q, %s) = %d, %v; want %d", c.text, c.currency, back, err, c.minor)
		}
	}
	for text, want := range map[string]int64{"1045": 104500, "1045.5": 104550, "1,045.00": 104500, " 1045.50 ": 104550, "1045.500": 104550} {
		if got, err := minorAmount(text, "KES"); err != nil || got != want {
			t.Errorf("minorAmount(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, bad := range []string{"", ".5", "10.001", "-1.00", "+1", "1e3", "abc", "1.2.3", "99999999999999999999"} {
		if got, err := minorAmount(bad, "KES"); err == nil {
			t.Errorf("minorAmount(%q) = %d, accepted", bad, got)
		}
	}
	if _, err := minorAmount("1.5", "UGX"); err == nil {
		t.Error("a decimal UGX amount accepted")
	}
	if _, err := decimalAmount(100, "XXX"); err == nil {
		t.Error("an unknown currency accepted")
	}
	if _, err := decimalAmount(-1, "KES"); err == nil {
		t.Error("a negative amount accepted")
	}
}

// TestFailureCode: a provider's reason as a stable code for the record,
// insufficient funds and cancellation told apart.
func TestFailureCode(t *testing.T) {
	for reason, want := range map[string]string{
		"Insufficient Funds": "insufficient_funds", "Transaction cancelled by customer": "cancelled_by_payer",
		"Declined": "declined", "Do Not Honour": "do_not_honour", "": "declined", "!!!": "declined",
		"3DS Authentication Failed.": "3ds_authentication_failed",
	} {
		if got := failureCode(reason); got != want {
			t.Errorf("failureCode(%q) = %q, want %q", reason, got, want)
		}
	}
}

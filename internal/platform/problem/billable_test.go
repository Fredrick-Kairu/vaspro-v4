package problem

import "testing"

// TestCode_Billable reads the catalogue's billable flag (task 7.6), and
// says when a code isn't in the catalogue.
func TestCode_Billable(t *testing.T) {
	for code, want := range map[Code]bool{DLR7001: false, RTE6020: false, VAL4000: false} {
		got, ok := code.Billable()
		if !ok || got != want {
			t.Errorf("%s.Billable() = %v, %v; want %v, true", code, got, ok, want)
		}
	}
	if _, ok := Code("DLR-0000").Billable(); ok {
		t.Error("an unknown code reports a billable flag")
	}
	billable := 0
	for c := range registry {
		if b, _ := c.Billable(); b {
			billable++
		}
	}
	t.Logf("%d of %d codes are billable", billable, len(registry))
}

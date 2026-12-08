package domain_test

import (
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
)

// TestPayNowAmount: an STK push asks for whole units, so Pay now asks
// for the balance rounded up (your answer of 7 Dec); billing moves the
// excess to the main wallet.
func TestPayNowAmount(t *testing.T) {
	for _, c := range []struct{ owed, want int64 }{{35264, 35300}, {116000, 116000}, {1, 100}, {100, 100}, {101, 200}, {0, 0}} {
		if got := domain.PayNowAmount(c.owed, 2); got != c.want {
			t.Errorf("PayNowAmount(%d) = %d, want %d", c.owed, got, c.want)
		}
	}
	if got := domain.PayNowAmount(1234, 0); got != 1234 {
		t.Errorf("a currency with no minor units: %d", got)
	}
}

package gsm7_test

import (
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/gsm7"
)

func TestFitsAndUnits(t *testing.T) {
	for _, c := range []struct {
		name, text string
		fits       bool
		units      int
	}{
		{"plain Latin", "Welcome\n1. Balance", true, 18},
		{"the basic table's specials", "@£$¥èéÇΔ_ÆßÉ¿§à", true, 15},
		{"an extension character counts two", "Pay €5 [now]", true, 15},
		{"every extension character", "\f^{}\\[~]|€", true, 20},
		{"a character outside both tables", "Karibu ✓", false, 8},
		{"an emoji counts two units", "Hi 😀", false, 5},
		{"Swahili is GSM-7", "Habari yako", true, 11},
		{"empty", "", true, 0},
	} {
		if got := gsm7.Fits(c.text); got != c.fits {
			t.Errorf("%s: Fits = %v, want %v", c.name, got, c.fits)
		}
		if got := gsm7.Units(c.text); got != c.units {
			t.Errorf("%s: Units = %d, want %d", c.name, got, c.units)
		}
	}
	if !gsm7.Extended('€') || gsm7.Extended('E') {
		t.Error("Extended")
	}
}

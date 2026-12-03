package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
)

// TestSegments is the segment counting golden table (ROADMAP Phase 7):
// GSM-7 basic and extended characters, UCS-2 with emoji, and the
// boundaries at 160/153 and 70/67. An extended character (two septets)
// and a surrogate pair (two UTF-16 units) are never split across
// segments, as handsets and SMSCs split them.
func TestSegments(t *testing.T) {
	a := func(n int) string { return strings.Repeat("a", n) }
	e := func(n int) string { return strings.Repeat("ê", n) } // not in GSM-7 (é is)
	cases := []struct {
		name     string
		text     string
		encoding domain.Encoding
		segments int
	}{
		// GSM-7, basic characters.
		{"one character", "a", domain.EncodingGSM7, 1},
		{"160 septets, one segment", a(160), domain.EncodingGSM7, 1},
		{"161 septets, two", a(161), domain.EncodingGSM7, 2},
		{"306 septets, two of 153", a(306), domain.EncodingGSM7, 2},
		{"307 septets, three", a(307), domain.EncodingGSM7, 3},
		{"the whole basic table is GSM-7", "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà", domain.EncodingGSM7, 1},
		{"é is GSM-7 (lower-case é is in the table)", "Karibu café", domain.EncodingGSM7, 1},
		// GSM-7, extended characters take two septets.
		{"the extension table is GSM-7", "^{}\\[~]|€\f", domain.EncodingGSM7, 1},
		{"80 euro signs are 160 septets", strings.Repeat("€", 80), domain.EncodingGSM7, 1},
		{"81 euro signs are 162 septets, two", strings.Repeat("€", 81), domain.EncodingGSM7, 2},
		{"159 septets and a brace is 161, two", a(159) + "{", domain.EncodingGSM7, 2},
		{"158 septets and a brace is 160, one", a(158) + "{", domain.EncodingGSM7, 1},
		{"an escape never split: 152 + € + 152 is three, not two", a(152) + "€" + a(152), domain.EncodingGSM7, 3},
		{"153 + € + 151 fits two exactly", a(153) + "€" + a(151), domain.EncodingGSM7, 2},
		// UCS-2.
		{"one character outside GSM-7 makes it UCS-2", a(100) + "ç", domain.EncodingUCS2, 2},
		{"70 units, one segment", e(70), domain.EncodingUCS2, 1},
		{"71 units, two", e(71), domain.EncodingUCS2, 2},
		{"134 units, two of 67", e(134), domain.EncodingUCS2, 2},
		{"135 units, three", e(135), domain.EncodingUCS2, 3},
		{"35 emoji are 70 units, one", strings.Repeat("😀", 35), domain.EncodingUCS2, 1},
		{"36 emoji are 72 units, two", strings.Repeat("😀", 36), domain.EncodingUCS2, 2},
		{"an emoji never split: 66 + 😀 + 66 is three, not two", e(66) + "😀" + e(66), domain.EncodingUCS2, 3},
		{"67 + 😀 + 65 fits two exactly", e(67) + "😀" + e(65), domain.EncodingUCS2, 2},
		{"Swahili with a curly apostrophe is UCS-2", "Habari ya leo? Tutaonana kesho’", domain.EncodingUCS2, 1},
		{"a tab isn't GSM-7", "a\tb", domain.EncodingUCS2, 1},
		// The most a message may be: 15 segments.
		{"15 GSM-7 segments", a(153 * 15), domain.EncodingGSM7, 15},
		{"15 UCS-2 segments", e(67 * 15), domain.EncodingUCS2, 15},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, n, err := domain.Segments(tc.text)
			if err != nil {
				t.Fatalf("Segments: %v", err)
			}
			if enc != tc.encoding || n != tc.segments {
				t.Fatalf("Segments = %s, %d; want %s, %d", enc, n, tc.encoding, tc.segments)
			}
		})
	}
}

func TestSegments_Refusals(t *testing.T) {
	cases := map[string]string{
		"empty":             "",
		"16 GSM-7 segments": strings.Repeat("a", 153*15+1),
		"16 UCS-2 segments": strings.Repeat("ê", 67*15+1),
		"not UTF-8":         "abc\xff",
		"a lone surrogate":  "a\xed\xa0\x80",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if enc, n, err := domain.Segments(text); !errors.Is(err, domain.ErrInvalidText) {
				t.Fatalf("Segments = %s, %d, %v; want ErrInvalidText", enc, n, err)
			}
		})
	}
}

func FuzzSegments(f *testing.F) {
	for _, s := range []string{"a", "€", "😀", "ê", strings.Repeat("a", 161), ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		enc, n, err := domain.Segments(s)
		if err != nil {
			return
		}
		if n < 1 || n > domain.MaxSegments || (enc != domain.EncodingGSM7 && enc != domain.EncodingUCS2) {
			t.Fatalf("Segments(%q) = %s, %d", s, enc, n)
		}
		// A longer text never needs fewer segments.
		if enc2, n2, err := domain.Segments(s + "a"); err == nil && enc2 == enc && n2 < n {
			t.Fatalf("Segments(%q) = %d but one more character gives %d", s, n, n2)
		}
	})
}

func TestParseRecipient(t *testing.T) {
	cases := []struct {
		in, e164 string
		network  msisdn.Network
	}{
		{"0712000001", "+254712000001", "SAFARICOM"},
		{"+254733000001", "+254733000001", "AIRTEL_KE"},
		{"254770000001", "+254770000001", "TELKOM_KE"},
		{"763000001", "+254763000001", "EQUITEL"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			r, err := domain.ParseRecipient(tc.in)
			if err != nil || r.E164 != tc.e164 || r.Network != tc.network {
				t.Fatalf("ParseRecipient(%q) = %+v, %v", tc.in, r, err)
			}
		})
	}
	for _, bad := range []string{"", "0712", "254130000001", "+447700900001", "07120000ab"} {
		t.Run("refuses "+bad, func(t *testing.T) {
			if r, err := domain.ParseRecipient(bad); !errors.Is(err, domain.ErrInvalidRecipient) {
				t.Fatalf("ParseRecipient(%q) = %+v, %v; want ErrInvalidRecipient", bad, r, err)
			}
		})
	}
}

func TestSenderID(t *testing.T) {
	allowed := []string{"VASPRO", "Vaspro_Info"}
	for in, want := range map[string]string{"VASPRO": "VASPRO", "vaspro": "VASPRO", "VASPRO_INFO": "Vaspro_Info"} {
		got, err := domain.SenderID(in, allowed)
		if err != nil || got != want {
			t.Errorf("SenderID(%q) = %q, %v; want %q (sent as the pack writes it)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "OTHER", "VASPRO ", " VASPRO", "VASPR0"} {
		if got, err := domain.SenderID(bad, allowed); !errors.Is(err, domain.ErrSenderNotAllowed) {
			t.Errorf("SenderID(%q) = %q, %v; want ErrSenderNotAllowed", bad, got, err)
		}
	}
	if _, err := domain.SenderID("VASPRO", nil); !errors.Is(err, domain.ErrSenderNotAllowed) {
		t.Errorf("no allowed senders: %v", err)
	}
}

func TestEncodingOfAndSegmentsFor(t *testing.T) {
	if domain.EncodingOf("Karibu café") != domain.EncodingGSM7 || domain.EncodingOf("Habari \U0001F600") != domain.EncodingUCS2 || domain.EncodingOf("") != domain.EncodingGSM7 {
		t.Error("EncodingOf")
	}
	cases := map[string]int{"a": 1, "": 1, "abc\xff": 1, strings.Repeat("a", 161): 2, strings.Repeat("a", 153*15+1): domain.MaxSegments}
	for text, want := range cases {
		if got := domain.SegmentsFor(text); got != want {
			t.Errorf("SegmentsFor(%.10q…) = %d, want %d", text, got, want)
		}
	}
}

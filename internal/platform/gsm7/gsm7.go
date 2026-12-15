// Package gsm7 is the GSM 03.38 default alphabet, as handsets show SMS
// and USSD text: a text that fits it travels in 7-bit septets (an
// extension character takes two); any other character makes the whole
// text UCS-2, counted in UTF-16 units. Moved from messaging (task 11.5).
package gsm7

import "strings"

// The default alphabet without the escape, and its extension table,
// whose characters take two septets (the escape and the character).
const (
	basic     = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"
	extension = "\f^{}\\[~]|€"
)

// Fits reports whether every character of text is in the alphabet.
func Fits(text string) bool {
	for _, r := range text {
		if !strings.ContainsRune(basic, r) && !strings.ContainsRune(extension, r) {
			return false
		}
	}
	return true
}

// Extended reports whether r is in the extension table (two septets).
func Extended(r rune) bool { return strings.ContainsRune(extension, r) }

// Units is text's length as sent: septets when it Fits, else UTF-16
// units.
func Units(text string) int {
	n := 0
	if Fits(text) {
		for _, r := range text {
			n++
			if Extended(r) {
				n++
			}
		}
		return n
	}
	for _, r := range text {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

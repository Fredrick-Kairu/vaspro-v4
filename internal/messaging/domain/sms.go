package domain

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/gsm7"
)

// Encoding is how a message's text goes to the handset.
type Encoding string

const (
	// EncodingGSM7 is the GSM 03.38 default alphabet: 7 bits a character,
	// 160 in one segment, 153 in each of several.
	EncodingGSM7 Encoding = "gsm7"
	// EncodingUCS2 is 16 bits a UTF-16 unit: 70 in one segment, 67 in
	// each of several. Any character outside GSM-7 makes the whole
	// message UCS-2.
	EncodingUCS2 Encoding = "ucs2"

	// MaxSegments is the most segments a message may have (data model
	// §11).
	MaxSegments = 15
)

var (
	// ErrInvalidText is empty text, text that isn't UTF-8, or text
	// longer than MaxSegments.
	ErrInvalidText = errors.New("message text is empty, not UTF-8 or longer than 15 segments")
	// ErrInvalidRecipient is a number that isn't a Kenyan mobile with an
	// operator.
	ErrInvalidRecipient = errors.New("not a mobile number v4 can send to")
	// ErrSenderNotAllowed is a sender ID the country's pack doesn't list.
	ErrSenderNotAllowed = errors.New("sender ID not allowed")
)

// Segments gives the encoding and segment count of a message's text.
// Concatenated segments carry a 6-byte header, so they hold 153 septets
// or 67 UTF-16 units; an extended character's two septets, or an emoji's
// surrogate pair, is never split between segments.
func Segments(text string) (Encoding, int, error) {
	if text == "" || !utf8.ValidString(text) {
		return "", 0, ErrInvalidText
	}
	enc := EncodingOf(text)
	single, multi := 160, 153
	width := func(r rune) int {
		if gsm7.Extended(r) {
			return 2
		}
		return 1
	}
	if enc == EncodingUCS2 {
		single, multi = 70, 67
		width = func(r rune) int {
			if r > 0xFFFF {
				return 2
			}
			return 1
		}
	}
	total := 0
	for _, r := range text {
		total += width(r)
	}
	if total <= single {
		return enc, 1, nil
	}
	segments, used := 1, 0
	for _, r := range text {
		w := width(r)
		if used+w > multi {
			segments++
			used = 0
		}
		used += w
	}
	if segments > MaxSegments {
		return "", 0, ErrInvalidText
	}
	return enc, segments, nil
}

// EncodingOf is GSM-7 if every character is in GSM 03.38's tables
// (platform/gsm7), else UCS-2.
func EncodingOf(text string) Encoding {
	if gsm7.Fits(text) {
		return EncodingGSM7
	}
	return EncodingUCS2
}

// SegmentsFor is Segments' count for any text, for a message stored
// rejected: 1 for text that's empty or not UTF-8, MaxSegments for text
// that's too long.
func SegmentsFor(text string) int {
	if _, n, err := Segments(text); err == nil {
		return n
	}
	if text != "" && utf8.ValidString(text) {
		return MaxSegments
	}
	return 1
}

// Recipient is a number messaging can send to, with its operator.
type Recipient struct {
	E164    string
	Network msisdn.Network
}

// ParseRecipient reads a Kenyan mobile in any spelling v3 accepted, and
// finds its operator from v3's prefix table (internal/msisdn). A number
// with no operator is refused, never sent on a fallback route.
func ParseRecipient(raw string) (Recipient, error) {
	n, network, err := msisdn.LookupKE(raw)
	if err != nil {
		return Recipient{}, fmt.Errorf("%w: %w", ErrInvalidRecipient, err)
	}
	return Recipient{E164: "+" + n, Network: network}, nil
}

// SenderID matches a client's sender ID to one the pack lists, ignoring
// case, and returns it as the pack writes it, which is how it's sent.
func SenderID(sender string, allowed []string) (string, error) {
	for _, a := range allowed {
		if sender != "" && strings.EqualFold(sender, a) {
			return a, nil
		}
	}
	return "", ErrSenderNotAllowed
}

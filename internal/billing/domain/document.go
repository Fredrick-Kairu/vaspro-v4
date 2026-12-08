package domain

import (
	"strconv"
	"strings"
	"time"
)

// A document's content (task 9.10b): what its PDF shows.

// FormatAmount writes minor units in major units with thousands
// separators, e.g. 116000 at exponent 2 is "1,160.00". Never a float.
func FormatAmount(minor int64, exponent int) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	digits := strconv.FormatInt(minor, 10)
	for len(digits) <= exponent {
		digits = "0" + digits
	}
	whole, frac := digits[:len(digits)-exponent], digits[len(digits)-exponent:]
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if exponent > 0 {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}

// ETIMSVerifyURL is the link a document's QR code carries, which KRA's
// checker opens: the seller's PIN, its branch and the receipt's
// signature (provisional, KRA's published receipt link; data model §6).
func ETIMSVerifyURL(tin, branch, signature string) string {
	return "https://etims.kra.go.ke/common/link/etims/receipt/indexEtimsReceiptData?Data=" + tin + branch + signature
}

// DocumentTitle is a document's heading: an invoice KRA accepted is a
// tax invoice; a top-up request is a request, never a tax document.
func DocumentTitle(kind string, etims bool) string {
	switch kind {
	case "credit_note":
		return "Credit note"
	case "topup_request":
		return "Top-up request"
	}
	if etims {
		return "Tax invoice"
	}
	return "Invoice"
}

// DueAt is when a delivered invoice falls due: the pack's payment terms
// in days from delivery, counted in the client's zone (data model §6:
// due only from delivery).
func DueAt(delivered time.Time, termsDays int, zone *time.Location) time.Time {
	return delivered.In(zone).AddDate(0, 0, termsDays).UTC()
}

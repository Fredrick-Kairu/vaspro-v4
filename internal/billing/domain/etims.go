package domain

import (
	"errors"
	"fmt"
	"math/big"
	"time"
)

// ErrNoItemCode: a line whose revenue code has no KRA item code in the
// pack; the document can't be submitted until finance supplies it.
var ErrNoItemCode = errors.New("domain: no eTIMS item code for the line's revenue code")

// etimsTaxTypes are KRA's tax types by VAT rate (provisional: KRA's OSCU
// specification; A exempt and D non-VAT aren't billed).
var etimsTaxTypes = map[string]string{"4/25": "B", "2/25": "E", "0": "C"}

// ETIMSTaxType is KRA's tax type for a VAT rate as a decimal.
func ETIMSTaxType(rate string) (string, error) {
	r, ok := new(big.Rat).SetString(rate)
	if !ok || rate == "" {
		return "", fmt.Errorf("domain: VAT rate %q", rate)
	}
	t, ok := etimsTaxTypes[r.RatString()]
	if !ok {
		return "", fmt.Errorf("domain: no eTIMS tax type for VAT at %s", rate)
	}
	return t, nil
}

// ETIMSLineIn is what a document's line gives eTIMS.
type ETIMSLineIn struct {
	Description string
	RevenueCode string
	NetMinor    int64
	TaxMinor    int64
	TaxRate     string
}

// ETIMSLine is one item of an eTIMS sale: KRA's prices include VAT, so
// the taxable amount is the line with its VAT.
type ETIMSLine struct {
	Seq          int
	ItemCode     string
	Name         string
	TaxType      string
	TaxableMinor int64
	TaxMinor     int64
}

// etimsNameMax is KRA's item name length (provisional).
const etimsNameMax = 200

// ETIMSLines turns a document's lines into eTIMS items, each with its
// revenue code's item code from the pack.
func ETIMSLines(lines []ETIMSLineIn, itemCode func(revenueCode string) (string, bool)) ([]ETIMSLine, error) {
	if len(lines) == 0 {
		return nil, errors.New("domain: an eTIMS sale needs lines")
	}
	out := make([]ETIMSLine, len(lines))
	for i, l := range lines {
		code, ok := itemCode(l.RevenueCode)
		if !ok || code == "" {
			return nil, fmt.Errorf("%w: %q", ErrNoItemCode, l.RevenueCode)
		}
		tt, err := ETIMSTaxType(l.TaxRate)
		if err != nil {
			return nil, err
		}
		name := []rune(l.Description)
		if len(name) > etimsNameMax {
			name = name[:etimsNameMax]
		}
		out[i] = ETIMSLine{Seq: i + 1, ItemCode: code, Name: string(name), TaxType: tt, TaxableMinor: l.NetMinor + l.TaxMinor, TaxMinor: l.TaxMinor}
	}
	return out, nil
}

// etimsWaits are the first retries' waits; after them, hourly.
var etimsWaits = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// etimsGiveUp is how long a document waits for KRA from its first attempt.
const etimsGiveUp = 24 * time.Hour

// ETIMSRetry is when a submission KRA didn't answer is tried again
// (your answers of 7 Dec): 1, 5 and 15 minutes after the attempts, then
// hourly; given up 24 hours after the first attempt.
func ETIMSRetry(first, now time.Time, attempts int) (next time.Time, giveUp bool) {
	if now.Sub(first) >= etimsGiveUp {
		return time.Time{}, true
	}
	wait := time.Hour
	if attempts >= 1 && attempts <= len(etimsWaits) {
		wait = etimsWaits[attempts-1]
	}
	return now.Add(wait), false
}

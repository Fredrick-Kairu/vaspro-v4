package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Asset is a client's code, shortcode or sender ID as it enters the
// register (data model §6, OQ-50).
type Asset struct {
	Kind, Label, CountryCode, RevenueCode, Currency, Interval string
	OperatorCode                                              string // "" when one fee covers every network
	FeeMinor                                                  int64
	PricesIncludeTax                                          bool
	BillingStartsOn                                           time.Time
}

// revenueOf is the revenue line each kind of asset earns (OQ-45).
var revenueOf = map[string]string{
	"ussd_code": "ussd", "ussd_shared_channel": "ussd", "ussd_extension_range": "ussd",
	"shortcode": "shortcode", "sender_id": "sender_id",
}

var countryCode = regexp.MustCompile(`^[A-Z]{2}$`)

// CheckAsset checks an asset before it's billed.
func CheckAsset(a Asset) error {
	rev, ok := revenueOf[a.Kind]
	switch {
	case !ok:
		return fmt.Errorf("%w: %q isn't a kind of asset", ErrInvalid, a.Kind)
	case a.RevenueCode != rev:
		return fmt.Errorf("%w: a %s earns %s revenue, not %q", ErrInvalid, a.Kind, rev, a.RevenueCode)
	case strings.TrimSpace(a.Label) == "" || len(a.Label) > 64:
		return fmt.Errorf("%w: an asset's label is 1 to 64 characters", ErrInvalid)
	case !countryCode.MatchString(a.CountryCode):
		return fmt.Errorf("%w: %q isn't a country code", ErrInvalid, a.CountryCode)
	case a.FeeMinor < 0:
		return fmt.Errorf("%w: an asset's fee can't be negative", ErrInvalid)
	case a.Interval != "month" && a.Interval != "year":
		return fmt.Errorf("%w: an asset is billed monthly or yearly", ErrInvalid)
	case a.BillingStartsOn.Year() < 2000:
		return fmt.Errorf("%w: an asset needs the day its billing starts", ErrInvalid)
	}
	return nil
}

// CheckRelease: an asset is released on or after the day its billing
// started.
func CheckRelease(startsOn, releasedOn time.Time) error {
	if releasedOn.Before(startsOn) {
		return fmt.Errorf("%w: released before its billing started (%s)", ErrInvalid, startsOn.Format(time.DateOnly))
	}
	return nil
}

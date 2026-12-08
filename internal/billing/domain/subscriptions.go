package domain

import (
	"errors"
	"fmt"
	"github.com/google/uuid"
	"net/mail"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrInvalid wraps every refused input (VAL-4000).
	ErrInvalid = errors.New("domain: not valid")
	// ErrIncludedTokens: a plan that includes tokens, which isn't sold
	// until granting them exists (OQ-45).
	ErrIncludedTokens = errors.New("domain: plans with included tokens can't be sold yet")
	// ErrNoTopups: the country takes no API top-ups, so has no maximum
	// for a recurring one (OQ-49).
	ErrNoTopups = errors.New("domain: the country has no top-up maximum")
)

// TopupDue is a recurring top-up's request on the invoice of the cycle
// starting on cycleStart (OQ-49): the whole cycle, once, never prorated,
// and only for the current cycle, so missed cycles aren't requested again
// and a billing-day change never splits one.
func TopupDue(next, cycleStart time.Time, billingDay int) (Period, time.Time, bool) {
	if next.After(cycleStart) {
		return Period{}, next, false
	}
	start, end := Cycle(cycleStart, billingDay)
	n := daysBetween(start, end)
	return Period{Start: start, End: end, Days: n, Of: n}, end, true
}

// NextCycleStart is the first billing day after today: when a new
// recurring top-up, or a resumed one, is first billed (OQ-49).
func NextCycleStart(today time.Time, billingDay int) time.Time {
	_, end := Cycle(today, billingDay)
	return end
}

// CheckTopupAmount: more than 0 and at most the country's API top-up
// maximum (OQ-49); 0 means the country takes none.
func CheckTopupAmount(amountMinor, maxMinor int64) error {
	if maxMinor <= 0 {
		return ErrNoTopups
	}
	if amountMinor <= 0 || amountMinor > maxMinor {
		return fmt.Errorf("%w: a recurring top-up is more than 0 and at most %d", ErrInvalid, maxMinor)
	}
	return nil
}

// PlanVersion is one version of a plan as staff enter it.
type PlanVersion struct {
	Code, Name       string
	Interval         string
	PriceMinor       int64
	PricesIncludeTax bool
	Includes         map[string]any
	EffectiveFrom    time.Time
	EffectiveTo      *time.Time
}

var planCode = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,39}$`)

// CheckPlan checks a plan version before it's stored.
func CheckPlan(p PlanVersion) error {
	switch {
	case !planCode.MatchString(p.Code):
		return fmt.Errorf("%w: a plan code is 2 to 40 lower-case letters, digits and hyphens", ErrInvalid)
	case strings.TrimSpace(p.Name) == "" || len(p.Name) > 100:
		return fmt.Errorf("%w: a plan's name is 1 to 100 characters", ErrInvalid)
	case p.Interval != "month" && p.Interval != "year":
		return fmt.Errorf("%w: a plan is monthly or yearly", ErrInvalid)
	case p.PriceMinor < 0:
		return fmt.Errorf("%w: a plan's price can't be negative", ErrInvalid)
	case p.EffectiveFrom.IsZero():
		return fmt.Errorf("%w: a plan version needs its start", ErrInvalid)
	case p.EffectiveTo != nil && !p.EffectiveTo.After(p.EffectiveFrom):
		return fmt.Errorf("%w: a plan version ends after it starts", ErrInvalid)
	case len(p.Includes) > 0:
		return ErrIncludedTokens
	}
	return nil
}

// ProfileChange is a client's change to its billing profile; nil fields
// stay as they are.
type ProfileChange struct {
	BillingDay     *int
	BillingEmail   *string
	BillingName    *string
	TaxPin         *string // "" clears it
	PostalAddress  *string // "" clears it
	AutoPay        *bool
	AutoPaySources []string // nil keeps them
	// AutoPayCardID is the saved card a card source charges (task
	// 9.7b), given with the sources; payments checks it's the account's
	// own, active card when it charges it.
	AutoPayCardID *uuid.UUID
}

var taxPin = regexp.MustCompile(`^[A-Z0-9]{1,32}$`)

// NeedsStepUp: changing the billing email or auto-pay redirects
// invoices or money (OQ-49).
func (c ProfileChange) NeedsStepUp() bool {
	return c.BillingEmail != nil || c.AutoPay != nil || c.AutoPaySources != nil || c.AutoPayCardID != nil
}

// CheckProfileChange checks a change before it's applied.
func CheckProfileChange(c ProfileChange) error {
	if c.BillingDay == nil && c.BillingEmail == nil && c.BillingName == nil && c.TaxPin == nil &&
		c.PostalAddress == nil && c.AutoPay == nil && c.AutoPaySources == nil && c.AutoPayCardID == nil {
		return fmt.Errorf("%w: nothing to change", ErrInvalid)
	}
	if c.BillingDay != nil && (*c.BillingDay < 1 || *c.BillingDay > 28) {
		return fmt.Errorf("%w: the billing day is 1 to 28", ErrInvalid)
	}
	if c.BillingEmail != nil {
		a, err := mail.ParseAddress(*c.BillingEmail)
		if err != nil || a.Address != *c.BillingEmail || a.Name != "" {
			return fmt.Errorf("%w: the billing email is a bare address", ErrInvalid)
		}
	}
	if c.BillingName != nil && (strings.TrimSpace(*c.BillingName) == "" || len(*c.BillingName) > 200) {
		return fmt.Errorf("%w: the billing name is 1 to 200 characters", ErrInvalid)
	}
	if c.TaxPin != nil && *c.TaxPin != "" && !taxPin.MatchString(*c.TaxPin) {
		return fmt.Errorf("%w: a tax PIN is up to 32 capital letters and digits", ErrInvalid)
	}
	if c.PostalAddress != nil && len(*c.PostalAddress) > 500 {
		return fmt.Errorf("%w: the postal address is at most 500 characters", ErrInvalid)
	}
	if c.AutoPaySources != nil {
		if len(c.AutoPaySources) == 0 {
			return fmt.Errorf("%w: auto-pay needs a source", ErrInvalid)
		}
		seen := map[string]bool{}
		for _, src := range c.AutoPaySources {
			switch {
			case seen[src]:
				return fmt.Errorf("%w: %s is listed twice", ErrInvalid, src)
			case src != "main_wallet" && src != "card":
				return fmt.Errorf("%w: %q isn't an auto-pay source", ErrInvalid, src)
			}
			seen[src] = true
		}
		if seen["card"] != (c.AutoPayCardID != nil && *c.AutoPayCardID != uuid.Nil) {
			return fmt.Errorf("%w: a card source names its saved card, and only then", ErrInvalid)
		}
	} else if c.AutoPayCardID != nil {
		return fmt.Errorf("%w: a saved card comes with the auto-pay sources", ErrInvalid)
	}
	return nil
}

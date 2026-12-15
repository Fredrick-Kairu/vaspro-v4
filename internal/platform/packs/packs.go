// Package packs loads and validates country packs (data model D-09;
// ROADMAP Stage A item A6): versioned, per-country rules, never in code.
package packs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/yaml"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
)

// Pack is a validated country pack. Only the fields task 0.10 needs are
// here; packs/schema.json already reserves operators/routes/rails/
// compliance_keywords/test_numbers for later tasks to add without a
// schema change — Pack grows to match once something reads them.
type Pack struct {
	Version     string
	CountryCode string
	Currency    money.Currency
	// Timezone and DataRegion are a new account's defaults (task 2.2a):
	// accounts.tenants.timezone and .region (data model §4).
	Timezone    string
	DataRegion  string
	Numbering   Numbering
	Tax         Tax
	SendWindows SendWindows
	// Services is each service's minimum tier and availability here,
	// keyed by accounts' service code (task 2.4).
	Services map[string]ServiceRule
	// KYB is business verification here (task 2.7); nil when the
	// country can't do KYB yet.
	KYB *KYB
	// Ledger is the ledger's country rules (task 3.7).
	Ledger Ledger
	// Rails are the country's payment rails (task 4.3).
	Rails []Rail
	// OptOut is consent and opt-out here (task 6.0); nil when the
	// country has no rules yet.
	OptOut *OptOut
	// SMS is SMS sending here (task 7.3); nil when the country can't
	// send SMS yet.
	SMS *SMS
	// RateCards are the standard rate cards the ledger syncs (task 7.6).
	RateCards []RateCard
	// Cards are the card providers' fee rules (task 9.7b); nil: no cards.
	Cards *Cards
	// APITopups are the guardrails on live API top-ups (task 8.2c-2); nil
	// when the country takes none.
	APITopups *APITopups
	// Billing is billing and invoicing here (task 9.0); nil when the
	// country isn't billed yet.
	Billing *Billing
	// Applications is applying for sender IDs, shortcodes and USSD codes
	// here (task 10.0); nil when the country takes none yet.
	Applications *Applications
	// USSD is USSD here (task 11.0); nil when the country has none yet.
	USSD *USSD
}

// USSD is a country's USSD rules (task 11.0, OQ-59; data model §14).
type USSD struct {
	// Gateways are the USSD gateways v4 takes sessions from (OQ-60), by
	// name.
	Gateways map[string]USSDGateway
	// ScreenChars is the characters per screen, in GSM-7 septets;
	// ScreenCharsUCS2 its length in UTF-16 units for a screen that isn't
	// GSM-7.
	ScreenChars     int
	ScreenCharsUCS2 int
	// BudgetMargin is kept back from each network's response budget for
	// v4's own work; less than every budget.
	BudgetMargin time.Duration
	Networks     map[string]USSDNetwork
	// LiveParentCodes are VASPRO's shared codes (OD-14), empty until
	// confirmed; SandboxParentCodes are the simulator's.
	LiveParentCodes    []string
	SandboxParentCodes []string
	// SelfServiceOpen is whether clients may take live channels and
	// ranges: once v3's allocations are reserved (11.9).
	SelfServiceOpen bool
	// RangeSize is the consecutive extensions in an extension range,
	// aligned to it (task 11.6).
	RangeSize int
	// ExtensionsFrom and ExtensionsTo bound the extensions self-service
	// offers on a parent code (task 11.6).
	ExtensionsFrom, ExtensionsTo int
	// CooloffDays is how long a released channel or range is kept from
	// anyone but its previous owner; ReleasedMessage what dialling it
	// shows meanwhile.
	CooloffDays     int
	ReleasedMessage string
	// SandboxCodesPerTenant caps an account's sandbox channels and ranges.
	SandboxCodesPerTenant int
	// The monthly fees, minor units; nil until finance sets them, which
	// refuses live allocation.
	SharedChannelFeeMinor  *int64
	ExtensionRangeFeeMinor *int64
	// FeesIncludeTax is whether those fees include VAT (task 11.6;
	// billable_asset.activated's prices_include_tax).
	FeesIncludeTax bool
	// UnavailableMessage is shown when a code can't serve a session and
	// its app has no message of its own.
	UnavailableMessage string
	// LowBalanceDays: warn when the wallet covers fewer days of the last
	// 7 days' average sessions.
	LowBalanceDays        int
	SandboxSessionsPerDay int
	// SandboxStepsPerMinute caps a tenant's simulator steps a minute
	// (task 11.8): each may call a client's URL.
	SandboxStepsPerMinute int
}

// USSDNetwork is one network's timing.
type USSDNetwork struct {
	// ResponseBudget is how long the gateway waits for v4's answer.
	ResponseBudget time.Duration
	// SessionTimeout is how long a session lives with no step.
	SessionTimeout time.Duration
}

// USSDGateway is one gateway's view of the networks (task 11.2).
type USSDGateway struct {
	// Networks maps the code the gateway sends to the pack's network.
	Networks map[string]string
	// Unconfirmed are networks whose code isn't known yet: they map
	// nothing.
	Unconfirmed []string
}

// GatewayNetwork is the pack's network for the code a gateway sent.
func (u *USSD) GatewayNetwork(gateway, code string) (string, bool) {
	n, ok := u.Gateways[gateway].Networks[code]
	return n, ok
}

// Network is a network's timing, if the country serves USSD on it.
func (u *USSD) Network(code string) (USSDNetwork, bool) {
	n, ok := u.Networks[code]
	return n, ok
}

// Applications is a country's rules for applications (task 10.0, OQ-53).
type Applications struct {
	// PaymentWindowDays is the days to pay an approved code, from the
	// invoice's delivery.
	PaymentWindowDays int
	// RenewalNoticeDays is how long before the operator's expiry date
	// renewal is due.
	RenewalNoticeDays int
	SLA               ApplicationSLA
	// Kinds holds the kinds offered here, keyed sender_id, shortcode or
	// ussd_code.
	Kinds map[string]ApplicationKind
}

// Kind is one kind's rules, if the country offers it.
func (a *Applications) Kind(kind string) (ApplicationKind, bool) {
	k, ok := a.Kinds[kind]
	return k, ok
}

// ApplicationSLA is staff's two timed steps: finding the operators'
// options, then applying for the chosen code.
type ApplicationSLA struct {
	Sourcing SLAStep `json:"sourcing"`
	Applying SLAStep `json:"applying"`
}

// SLAStep is when staff are warned, then when the step is breached, in
// working days.
type SLAStep struct {
	WarnWorkingDays   int `json:"warn_working_days"`
	BreachWorkingDays int `json:"breach_working_days"`
}

// ApplicationKind is the networks an application may name and the
// documents it needs.
type ApplicationKind struct {
	Networks          []string `json:"networks"`
	RequiredDocuments []string `json:"required_documents"`
}

// BillingRevenueLines are the revenue lines an invoice line belongs to,
// each with its own tax authority item code (OQ-45).
var BillingRevenueLines = []string{"sms", "sender_id", "ussd", "shortcode", "plan"}

// Billing is a country's billing rules (task 9.0, OQ-45).
type Billing struct {
	// PaymentTermsDays is the days from issue to due.
	PaymentTermsDays int
	Dunning          Dunning
	// AutoSuspend suspends unpaid assets at the suspension step; false
	// queues them for staff to confirm.
	AutoSuspend      bool
	InvoicePrefix    string
	CreditNotePrefix string
	// TopupRequestPrefix numbers recurring top-up requests, which aren't
	// tax documents (OQ-48).
	TopupRequestPrefix string
	// ETIMS: invoices and credit notes go through KRA's eTIMS first.
	ETIMS bool
	// ItemCodes holds the revenue lines whose code finance has supplied.
	ItemCodes map[string]string
}

// ItemCode is a revenue line's tax authority item code, if supplied.
func (b *Billing) ItemCode(line string) (string, bool) {
	c, ok := b.ItemCodes[line]
	return c, ok
}

// Dunning is the days around the due date for each step; a reminder also
// goes on the due date.
type Dunning struct {
	ReminderBeforeDays int `json:"reminder_before_days"`
	ReminderAfterDays  int `json:"reminder_after_days"`
	FinalNoticeDays    int `json:"final_notice_days"`
	SuspendAfterDays   int `json:"suspend_after_days"`
}

// APITopups bounds live top-ups an API client starts (OQ-38): at most
// MaxAmountMinor each, and PerHour per account in a rolling hour.
type APITopups struct {
	MaxAmountMinor int64
	PerHour        int
}

// Cards are a country's card providers (task 9.7b, OQ-51).
type Cards struct {
	Providers []CardProvider
}

// CardProvider is how a card provider's fee reaches the client: the
// provider adds it at checkout, or VASPRO adds FeeBPS of the base amount
// (rounded up) plus FeeFixedMinor before creating the payment. A nil
// rate is one finance hasn't supplied yet.
type CardProvider struct {
	Code            string
	Rail            string
	ProviderAddsFee bool
	FeeBPS          *int64
	FeeFixedMinor   *int64
}

// Provider is a provider's rules, if the country has it.
func (c *Cards) Provider(code string) (CardProvider, bool) {
	if c == nil {
		return CardProvider{}, false
	}
	for _, p := range c.Providers {
		if p.Code == code {
			return p, true
		}
	}
	return CardProvider{}, false
}

// Fee is what VASPRO adds to a card payment of amountMinor through the
// provider: 0 where the provider adds its own. ok is false for a
// provider the country doesn't have, one whose rate isn't known yet, or
// an amount too large to work out exactly.
func (c *Cards) Fee(code string, amountMinor int64) (fee int64, ok bool) {
	p, found := c.Provider(code)
	switch {
	case !found || amountMinor <= 0:
		return 0, false
	case p.ProviderAddsFee:
		return 0, true
	case p.FeeBPS == nil || p.FeeFixedMinor == nil || amountMinor > math.MaxInt64/10000:
		return 0, false
	}
	return (amountMinor**p.FeeBPS+9999)/10000 + *p.FeeFixedMinor, true
}

// RateCard is how many tokens one event of a service uses (task 7.6).
// Operator and Variant are empty for any.
type RateCard struct {
	Service  string
	Operator string
	Variant  string
	// TokensPerEvent is a decimal, more than 0, at most 6 places.
	TokensPerEvent string
	// EffectiveFrom is midnight UTC of the card's date.
	EffectiveFrom time.Time
}

// SMS is a country's SMS rules (task 7.3, data model §11).
type SMS struct {
	// Validity is how long a sent message waits for a final delivery
	// report before it's expired.
	Validity time.Duration
	// ExpiredBillable charges an expired message.
	ExpiredBillable bool
	// SenderIDs are the sender IDs VASPRO sends on here, as written; a
	// client's sender matches one ignoring case.
	SenderIDs []string
	// HandoffAttempts is the most times a message is handed to the
	// engine.
	HandoffAttempts int
	// BillUnknownFailure charges a failure whose reason isn't known
	// (DLR-7099) when the SMSC had accepted the message (task 7.9).
	BillUnknownFailure bool
	// ResubmitBackoff is the wait before each retry of a submission the
	// SMSC refused, the last repeated.
	ResubmitBackoff []time.Duration
	// DLRReasons maps a failed report's stat/err to its DLR- reason.
	DLRReasons []DLRReason
	// PermanentErrors are err codes whose refusals aren't retried.
	PermanentErrors []PermanentError
}

// DLRReason is one stat/err → DLR- reason, for one operator or all.
// Stat or Err (or both) is set.
type DLRReason struct {
	Network string `json:"network"`
	Stat    string `json:"stat"`
	Err     string `json:"err"`
	Code    string `json:"code"`
}

// PermanentError is an err code, for one operator or all, whose refused
// submissions aren't handed off again.
type PermanentError struct {
	Network string `json:"network"`
	Err     string `json:"err"`
}

// Rail is one payment rail in a country (data model §7's payments.rails).
type Rail struct {
	Code         string
	Kind         string
	Capabilities []string
	Status       string
	// VASPROTopups: clients top up on VASPRO's own paybill on this rail.
	VASPROTopups bool
}

// TopupRail is the rail clients top up on here, if the country has one.
func (p *Pack) TopupRail() (Rail, bool) {
	for _, r := range p.Rails {
		if r.VASPROTopups {
			return r, true
		}
	}
	return Rail{}, false
}

// Ledger is a country's ledger rules.
type Ledger struct {
	// ReversalFinanceLeadMinor: a reversal of at least this many minor
	// units needs a finance lead (OQ-18); nil means every reversal does.
	ReversalFinanceLeadMinor *int64
}

// KYB is a country's business verification rule.
type KYB struct {
	Registry          string   // BRS, BRELA, URSB
	TaxIDLabel        string   // KRA PIN, TIN
	RequiredDocuments []string // document types KYB needs uploaded (task 2.8)
}

// ServiceRule is one service's rule in a country.
type ServiceRule struct {
	MinTier string
	Enabled bool
}

type Numbering struct {
	CountryCode                     string
	TrunkPrefix                     string
	NationalSignificantNumberLength int
	// MobilePrefixes are what a mobile's national significant number
	// starts with (task 6.0), sorted; empty when not set.
	MobilePrefixes []string
}

// OptOut is a country's consent rules (task 6.0, data model §10).
type OptOut struct {
	// PromotionalRequiresOptIn: promotional messages need a recorded
	// grant; otherwise only a withdrawal stops them.
	PromotionalRequiresOptIn bool
	// Stop and Start are the reply keywords, upper case, that withdraw
	// and give back consent to promotional messages.
	Stop  []string
	Start []string
}

type Tax struct {
	VATRateBasisPoints    money.VATRateBasisPoints
	VATInclusiveByDefault bool
	// VATEffectiveFrom is the date the rate applies from (task 3.5),
	// midnight UTC.
	VATEffectiveFrom time.Time
}

type SendWindow struct {
	Start    string
	End      string
	Timezone string
}

type SendWindows struct {
	Promotional SendWindow
}

// jsonPack mirrors packs/schema.json's shape for decoding; Parse decodes
// into this only after schema validation has already passed, so its
// fields can assume the shape is correct.
type jsonPack struct {
	Version     string `json:"version"`
	CountryCode string `json:"country_code"`
	Timezone    string `json:"timezone"`
	DataRegion  string `json:"data_region"`
	Currency    struct {
		Code     string `json:"code"`
		Exponent int    `json:"exponent"`
	} `json:"currency"`
	Numbering struct {
		CountryCode                     string   `json:"country_code"`
		TrunkPrefix                     string   `json:"trunk_prefix"`
		NationalSignificantNumberLength int      `json:"national_significant_number_length"`
		MobilePrefixes                  []string `json:"mobile_prefixes"`
	} `json:"numbering"`
	OptOut *struct {
		PromotionalRequiresOptIn bool     `json:"promotional_requires_opt_in"`
		Stop                     []string `json:"stop"`
		Start                    []string `json:"start"`
	} `json:"opt_out"`
	APITopups *struct {
		MaxAmountMinor int64 `json:"max_amount_minor"`
		PerHour        int   `json:"per_hour"`
	} `json:"api_topups"`
	Cards *struct {
		Providers []struct {
			Code            string `json:"code"`
			Rail            string `json:"rail"`
			ProviderAddsFee bool   `json:"provider_adds_fee"`
			FeeBPS          *int64 `json:"fee_bps"`
			FeeFixedMinor   *int64 `json:"fee_fixed_minor"`
		} `json:"providers"`
	} `json:"cards"`
	Billing *struct {
		PaymentTermsDays   int                `json:"payment_terms_days"`
		Dunning            Dunning            `json:"dunning"`
		AutoSuspend        bool               `json:"auto_suspend"`
		InvoicePrefix      string             `json:"invoice_prefix"`
		CreditNotePrefix   string             `json:"credit_note_prefix"`
		TopupRequestPrefix string             `json:"topup_request_prefix"`
		ETIMS              bool               `json:"etims"`
		ItemCodes          map[string]*string `json:"item_codes"`
	} `json:"billing"`
	Applications *struct {
		PaymentWindowDays int                        `json:"payment_window_days"`
		RenewalNoticeDays int                        `json:"renewal_notice_days"`
		SLA               ApplicationSLA             `json:"sla"`
		Kinds             map[string]ApplicationKind `json:"kinds"`
	} `json:"applications"`
	USSD *struct {
		Gateways map[string]struct {
			Networks map[string]*string `json:"networks"`
		} `json:"gateways"`
		ScreenChars     int    `json:"screen_chars"`
		ScreenCharsUCS2 int    `json:"screen_chars_ucs2"`
		BudgetMargin    string `json:"budget_margin"`
		Networks        map[string]struct {
			ResponseBudget string `json:"response_budget"`
			SessionTimeout string `json:"session_timeout"`
		} `json:"networks"`
		SharedCodes struct {
			Live            []string `json:"live"`
			Sandbox         []string `json:"sandbox"`
			SelfServiceOpen bool     `json:"self_service_open"`
			RangeSize       int      `json:"range_size"`
			Extensions      struct {
				From int `json:"from"`
				To   int `json:"to"`
			} `json:"extensions"`
			CooloffDays           int `json:"cooloff_days"`
			SandboxCodesPerTenant int `json:"sandbox_codes_per_tenant"`
		} `json:"shared_codes"`
		Fees struct {
			SharedChannelMinor  *int64 `json:"shared_channel_minor"`
			ExtensionRangeMinor *int64 `json:"extension_range_minor"`
			PricesIncludeTax    bool   `json:"prices_include_tax"`
		} `json:"fees"`
		UnavailableMessage    string `json:"unavailable_message"`
		ReleasedMessage       string `json:"released_message"`
		LowBalanceDays        int    `json:"low_balance_days"`
		SandboxSessionsPerDay int    `json:"sandbox_sessions_per_day"`
		SandboxStepsPerMinute int    `json:"sandbox_steps_per_minute"`
	} `json:"ussd"`
	RateCards []struct {
		Service        string `json:"service"`
		Operator       string `json:"operator"`
		Variant        string `json:"variant"`
		TokensPerEvent string `json:"tokens_per_event"`
		EffectiveFrom  string `json:"effective_from"`
	} `json:"rate_cards"`
	SMS *struct {
		Validity           string           `json:"validity"`
		ExpiredBillable    bool             `json:"expired_billable"`
		SenderIDs          []string         `json:"sender_ids"`
		HandoffAttempts    int              `json:"handoff_attempts"`
		BillUnknownFailure bool             `json:"bill_unknown_failure"`
		ResubmitBackoff    []string         `json:"resubmit_backoff"`
		DLRReasons         []DLRReason      `json:"dlr_reasons"`
		PermanentErrors    []PermanentError `json:"permanent_errors"`
	} `json:"sms"`
	Tax struct {
		VATRateBasisPoints    int64  `json:"vat_rate_basis_points"`
		VATInclusiveByDefault bool   `json:"vat_inclusive_by_default"`
		VATEffectiveFrom      string `json:"vat_effective_from"`
	} `json:"tax"`
	SendWindows struct {
		Promotional struct {
			Start    string `json:"start"`
			End      string `json:"end"`
			Timezone string `json:"timezone"`
		} `json:"promotional"`
	} `json:"send_windows"`
	KYB *struct {
		Registry          string   `json:"registry"`
		TaxIDLabel        string   `json:"tax_id_label"`
		RequiredDocuments []string `json:"required_documents"`
	} `json:"kyb"`
	Ledger struct {
		ReversalFinanceLeadMinor *int64 `json:"reversal_finance_lead_minor"`
	} `json:"ledger"`
	Services map[string]struct {
		MinTier string `json:"min_tier"`
		Enabled *bool  `json:"enabled"`
	} `json:"services"`
	Rails []struct {
		Code         string   `json:"code"`
		Kind         string   `json:"kind"`
		Capabilities []string `json:"capabilities"`
		Status       string   `json:"status"`
		VASPROTopups bool     `json:"vaspro_topups"`
	} `json:"rails"`
}

// Parse validates packYAML against schemaJSON and decodes it into a
// Pack. Pure function over bytes, so it's testable without touching the
// filesystem (same shape as tools/errcodes.Generate).
func Parse(schemaJSON, packYAML []byte) (*Pack, error) {
	packJSON, err := validateYAML(schemaJSON, packYAML, "pack")
	if err != nil {
		return nil, err
	}

	var jp jsonPack
	if err := json.Unmarshal(packJSON, &jp); err != nil {
		return nil, fmt.Errorf("packs: decoding validated pack: %w", err)
	}

	services := make(map[string]ServiceRule, len(jp.Services))
	for code, r := range jp.Services {
		services[code] = ServiceRule{MinTier: r.MinTier, Enabled: r.Enabled == nil || *r.Enabled}
	}

	vatFrom, err := time.Parse(time.DateOnly, jp.Tax.VATEffectiveFrom)
	if err != nil {
		return nil, fmt.Errorf("packs: tax.vat_effective_from %q is not a date: %w", jp.Tax.VATEffectiveFrom, err)
	}

	rails := make([]Rail, len(jp.Rails))
	topups := 0
	for i, r := range jp.Rails {
		rails[i] = Rail{Code: r.Code, Kind: r.Kind, Capabilities: r.Capabilities, Status: r.Status, VASPROTopups: r.VASPROTopups}
		if r.VASPROTopups {
			topups++
		}
	}
	if topups > 1 {
		return nil, fmt.Errorf("packs: %d rails carry VASPRO's top-ups; at most one may", topups)
	}

	mobile := slices.Sorted(slices.Values(jp.Numbering.MobilePrefixes))

	var optOut *OptOut
	if jp.OptOut != nil {
		for _, k := range jp.OptOut.Start {
			if slices.Contains(jp.OptOut.Stop, k) {
				return nil, fmt.Errorf("packs: opt-out keyword %q is both stop and start", k)
			}
		}
		optOut = &OptOut{PromotionalRequiresOptIn: jp.OptOut.PromotionalRequiresOptIn, Stop: jp.OptOut.Stop, Start: jp.OptOut.Start}
	}

	sms, err := parseSMS(jp)
	if err != nil {
		return nil, err
	}
	rateCards, err := parseRateCards(jp)
	if err != nil {
		return nil, err
	}

	var kyb *KYB
	if jp.KYB != nil {
		kyb = &KYB{Registry: jp.KYB.Registry, TaxIDLabel: jp.KYB.TaxIDLabel, RequiredDocuments: jp.KYB.RequiredDocuments}
	}

	var apiTopups *APITopups
	if a := jp.APITopups; a != nil {
		apiTopups = &APITopups{MaxAmountMinor: a.MaxAmountMinor, PerHour: a.PerHour}
	}
	billing, err := parseBilling(jp)
	if err != nil {
		return nil, err
	}
	cards, err := parseCards(jp, rails)
	if err != nil {
		return nil, err
	}
	applications, err := parseApplications(jp)
	if err != nil {
		return nil, err
	}
	ussd, err := parseUSSD(jp)
	if err != nil {
		return nil, err
	}
	return &Pack{
		USSD:         ussd,
		Applications: applications,
		Billing:      billing,
		Cards:        cards,
		APITopups:    apiTopups,
		Ledger:       Ledger{ReversalFinanceLeadMinor: jp.Ledger.ReversalFinanceLeadMinor},
		Rails:        rails,
		KYB:          kyb,
		OptOut:       optOut,
		SMS:          sms,
		RateCards:    rateCards,
		Services:     services,
		Version:      jp.Version,
		CountryCode:  jp.CountryCode,
		Currency:     money.Currency{Code: jp.Currency.Code, Exponent: jp.Currency.Exponent},
		Timezone:     jp.Timezone,
		DataRegion:   jp.DataRegion,
		Numbering: Numbering{
			CountryCode:                     jp.Numbering.CountryCode,
			TrunkPrefix:                     jp.Numbering.TrunkPrefix,
			NationalSignificantNumberLength: jp.Numbering.NationalSignificantNumberLength,
			MobilePrefixes:                  mobile,
		},
		Tax: Tax{
			VATRateBasisPoints:    money.VATRateBasisPoints(jp.Tax.VATRateBasisPoints),
			VATInclusiveByDefault: jp.Tax.VATInclusiveByDefault,
			VATEffectiveFrom:      vatFrom,
		},
		SendWindows: SendWindows{
			Promotional: SendWindow{
				Start:    jp.SendWindows.Promotional.Start,
				End:      jp.SendWindows.Promotional.End,
				Timezone: jp.SendWindows.Promotional.Timezone,
			},
		},
	}, nil
}

// Load reads schemaPath and packPath from disk and calls Parse.
func Load(schemaPath, packPath string) (*Pack, error) {
	schemaJSON, err := os.ReadFile(schemaPath) //nolint:gosec // schemaPath is a caller-supplied config value (e.g. "packs/schema.json"), not untrusted input
	if err != nil {
		return nil, fmt.Errorf("packs: reading schema %s: %w", schemaPath, err)
	}
	packYAML, err := os.ReadFile(packPath) //nolint:gosec // same: packPath is a caller-supplied config value
	if err != nil {
		return nil, fmt.Errorf("packs: reading pack %s: %w", packPath, err)
	}
	return Parse(schemaJSON, packYAML)
}

// LoadPinned is Load, then errors unless the pack's own Version equals
// wantVersion — a service pins the exact pack version it was built and
// tested against, so an unrelated pack upgrade can't change its
// behavior silently underneath it.
func LoadPinned(schemaPath, packPath, wantVersion string) (*Pack, error) {
	p, err := Load(schemaPath, packPath)
	if err != nil {
		return nil, err
	}
	if p.Version != wantVersion {
		return nil, fmt.Errorf("packs: %s: version pin mismatch: want %q, got %q", packPath, wantVersion, p.Version)
	}
	return p, nil
}

// maxSMSValidity is the longest a message may wait for its report.
const maxSMSValidity = 7 * 24 * time.Hour

func parseSMS(jp jsonPack) (*SMS, error) {
	if jp.SMS == nil {
		return nil, nil
	}
	validity, err := time.ParseDuration(jp.SMS.Validity)
	if err != nil || validity <= 0 || validity > maxSMSValidity {
		return nil, fmt.Errorf("packs: sms validity %q must be more than 0 and at most %s", jp.SMS.Validity, maxSMSValidity)
	}
	seen := map[string]bool{}
	for _, s := range jp.SMS.SenderIDs {
		k := strings.ToLower(s)
		if seen[k] {
			return nil, fmt.Errorf("packs: sender ID %q is listed twice (ignoring case)", s)
		}
		seen[k] = true
	}
	var backoff []time.Duration
	for _, b := range jp.SMS.ResubmitBackoff {
		d, err := time.ParseDuration(b)
		if err != nil || d <= 0 || d > 24*time.Hour {
			return nil, fmt.Errorf("packs: resubmit_backoff %q must be more than 0 and at most 24h", b)
		}
		backoff = append(backoff, d)
	}
	reasons := map[DLRReason]bool{}
	for _, r := range jp.SMS.DLRReasons {
		k := DLRReason{Network: r.Network, Stat: r.Stat, Err: r.Err}
		if reasons[k] {
			return nil, fmt.Errorf("packs: dlr_reasons lists network %q, stat %q, err %q twice", r.Network, r.Stat, r.Err)
		}
		reasons[k] = true
	}
	permanent := map[PermanentError]bool{}
	for _, e := range jp.SMS.PermanentErrors {
		if permanent[e] {
			return nil, fmt.Errorf("packs: permanent_errors lists network %q, err %q twice", e.Network, e.Err)
		}
		permanent[e] = true
	}
	return &SMS{
		Validity:           validity,
		ExpiredBillable:    jp.SMS.ExpiredBillable,
		SenderIDs:          jp.SMS.SenderIDs,
		HandoffAttempts:    jp.SMS.HandoffAttempts,
		BillUnknownFailure: jp.SMS.BillUnknownFailure,
		ResubmitBackoff:    backoff,
		DLRReasons:         jp.SMS.DLRReasons,
		PermanentErrors:    jp.SMS.PermanentErrors,
	}, nil
}

func parseRateCards(jp jsonPack) ([]RateCard, error) {
	var out []RateCard
	for _, c := range jp.RateCards {
		if strings.Trim(strings.ReplaceAll(c.TokensPerEvent, ".", ""), "0") == "" {
			return nil, fmt.Errorf("packs: rate card for %s: tokens_per_event must be more than 0", c.Service)
		}
		from, err := time.Parse(time.DateOnly, c.EffectiveFrom)
		if err != nil {
			return nil, fmt.Errorf("packs: rate card for %s: effective_from %q: %w", c.Service, c.EffectiveFrom, err)
		}
		card := RateCard{Service: c.Service, Operator: c.Operator, Variant: c.Variant, TokensPerEvent: c.TokensPerEvent, EffectiveFrom: from}
		for _, o := range out {
			if o.Service == card.Service && o.Operator == card.Operator && o.Variant == card.Variant && o.EffectiveFrom.Equal(card.EffectiveFrom) {
				return nil, fmt.Errorf("packs: two rate cards for %s, %q, %q from %s", card.Service, card.Operator, card.Variant, c.EffectiveFrom)
			}
		}
		out = append(out, card)
	}
	return out, nil
}

// validateYAML converts a YAML document to JSON and checks it against a
// JSON Schema; what names the document in errors.
func validateYAML(schemaJSON, doc []byte, what string) ([]byte, error) {
	docJSON, err := yaml.YAMLToJSON(doc)
	if err != nil {
		return nil, fmt.Errorf("packs: %s is not valid YAML: %w", what, err)
	}
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("packs: schema is not valid JSON: %w", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("schema.json", schemaDoc); err != nil {
		return nil, fmt.Errorf("packs: loading schema: %w", err)
	}
	schema, err := compiler.Compile("schema.json")
	if err != nil {
		return nil, fmt.Errorf("packs: compiling schema: %w", err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(docJSON))
	if err != nil {
		return nil, fmt.Errorf("packs: %s is not valid JSON after YAML conversion: %w", what, err)
	}
	if err := schema.Validate(instance); err != nil {
		return nil, fmt.Errorf("packs: %s failed schema validation: %w", what, err)
	}
	return docJSON, nil
}

// parseBilling checks what the schema can't: the steps after the due date
// in order, and a prefix of its own for each document type.
func parseBilling(jp jsonPack) (*Billing, error) {
	b := jp.Billing
	if b == nil {
		return nil, nil
	}
	d := b.Dunning
	if d.FinalNoticeDays <= d.ReminderAfterDays || d.SuspendAfterDays <= d.FinalNoticeDays {
		return nil, fmt.Errorf("packs: billing.dunning steps after the due date must come in order (%d, %d, %d days)",
			d.ReminderAfterDays, d.FinalNoticeDays, d.SuspendAfterDays)
	}
	if b.InvoicePrefix == b.CreditNotePrefix || b.InvoicePrefix == b.TopupRequestPrefix || b.CreditNotePrefix == b.TopupRequestPrefix {
		return nil, fmt.Errorf("packs: billing's three prefixes must differ (%q, %q, %q)", b.InvoicePrefix, b.CreditNotePrefix, b.TopupRequestPrefix)
	}
	codes := make(map[string]string)
	for line, c := range b.ItemCodes {
		if c != nil {
			codes[line] = *c
		}
	}
	return &Billing{
		PaymentTermsDays: b.PaymentTermsDays, Dunning: d, AutoSuspend: b.AutoSuspend,
		InvoicePrefix: b.InvoicePrefix, CreditNotePrefix: b.CreditNotePrefix, TopupRequestPrefix: b.TopupRequestPrefix,
		ETIMS: b.ETIMS, ItemCodes: codes,
	}, nil
}

// parseApplications checks what the schema can't: each SLA warns before
// it's breached.
func parseApplications(jp jsonPack) (*Applications, error) {
	a := jp.Applications
	if a == nil {
		return nil, nil
	}
	for name, step := range map[string]SLAStep{"sourcing": a.SLA.Sourcing, "applying": a.SLA.Applying} {
		if step.WarnWorkingDays >= step.BreachWorkingDays {
			return nil, fmt.Errorf("packs: applications.sla.%s warns at %d working days, not before its breach at %d",
				name, step.WarnWorkingDays, step.BreachWorkingDays)
		}
	}
	return &Applications{
		PaymentWindowDays: a.PaymentWindowDays, RenewalNoticeDays: a.RenewalNoticeDays,
		SLA: a.SLA, Kinds: a.Kinds,
	}, nil
}

// parseUSSD checks what the schema can't: each budget below its
// network's timeout and above the margin, no parent code both live and
// in the sandbox, self-service only with a live code, and a USSD rate
// card for each network.
func parseUSSD(jp jsonPack) (*USSD, error) {
	u := jp.USSD
	if u == nil {
		return nil, nil
	}
	margin, err := time.ParseDuration(u.BudgetMargin)
	if err != nil || margin <= 0 {
		return nil, fmt.Errorf("packs: ussd budget_margin %q must be more than 0", u.BudgetMargin)
	}
	rated := map[string]bool{}
	for _, rc := range jp.RateCards {
		if rc.Service == "ussd" {
			rated[rc.Operator] = true
		}
	}
	networks := make(map[string]USSDNetwork, len(u.Networks))
	for code, n := range u.Networks {
		budget, err := time.ParseDuration(n.ResponseBudget)
		if err != nil {
			return nil, fmt.Errorf("packs: ussd %s response_budget %q: %w", code, n.ResponseBudget, err)
		}
		timeout, err := time.ParseDuration(n.SessionTimeout)
		if err != nil {
			return nil, fmt.Errorf("packs: ussd %s session_timeout %q: %w", code, n.SessionTimeout, err)
		}
		if budget >= timeout {
			return nil, fmt.Errorf("packs: ussd %s's response budget %s isn't shorter than its session timeout %s", code, budget, timeout)
		}
		if margin >= budget {
			return nil, fmt.Errorf("packs: ussd budget_margin %s leaves nothing of %s's response budget %s", margin, code, budget)
		}
		if !rated[code] {
			return nil, fmt.Errorf("packs: ussd network %s has no rate card for service ussd", code)
		}
		networks[code] = USSDNetwork{ResponseBudget: budget, SessionTimeout: timeout}
	}
	if u.ScreenCharsUCS2 >= u.ScreenChars {
		return nil, fmt.Errorf("packs: ussd screen_chars_ucs2 %d isn't less than screen_chars %d", u.ScreenCharsUCS2, u.ScreenChars)
	}
	gateways, err := parseUSSDGateways(u.Gateways, networks)
	if err != nil {
		return nil, err
	}
	for _, c := range u.SharedCodes.Live {
		if slices.Contains(u.SharedCodes.Sandbox, c) {
			return nil, fmt.Errorf("packs: ussd parent code %s is both live and the sandbox's", c)
		}
	}
	if u.SharedCodes.SelfServiceOpen && len(u.SharedCodes.Live) == 0 {
		return nil, fmt.Errorf("packs: ussd self-service is open with no live parent code")
	}
	if ext := u.SharedCodes.Extensions; roundUp(ext.From, u.SharedCodes.RangeSize)+u.SharedCodes.RangeSize-1 > ext.To {
		return nil, fmt.Errorf("packs: ussd extensions %d to %d hold no aligned range of %d", ext.From, ext.To, u.SharedCodes.RangeSize)
	}
	return &USSD{
		Gateways: gateways, ScreenChars: u.ScreenChars, ScreenCharsUCS2: u.ScreenCharsUCS2, BudgetMargin: margin, Networks: networks,
		LiveParentCodes: u.SharedCodes.Live, SandboxParentCodes: u.SharedCodes.Sandbox,
		SelfServiceOpen: u.SharedCodes.SelfServiceOpen, RangeSize: u.SharedCodes.RangeSize,
		ExtensionsFrom: u.SharedCodes.Extensions.From, ExtensionsTo: u.SharedCodes.Extensions.To,
		CooloffDays: u.SharedCodes.CooloffDays, ReleasedMessage: u.ReleasedMessage,
		SandboxCodesPerTenant: u.SharedCodes.SandboxCodesPerTenant,
		SharedChannelFeeMinor: u.Fees.SharedChannelMinor, ExtensionRangeFeeMinor: u.Fees.ExtensionRangeMinor,
		FeesIncludeTax:     u.Fees.PricesIncludeTax,
		UnavailableMessage: u.UnavailableMessage, LowBalanceDays: u.LowBalanceDays,
		SandboxSessionsPerDay: u.SandboxSessionsPerDay, SandboxStepsPerMinute: u.SandboxStepsPerMinute,
	}, nil
}

// roundUp is n rounded up to a multiple of m.
func roundUp(n, m int) int { return (n + m - 1) / m * m }

// parseUSSDGateways checks each gateway's network codes: a code names a
// network the block serves, and one network only; a null code is a
// placeholder.
func parseUSSDGateways(in map[string]struct {
	Networks map[string]*string `json:"networks"`
}, served map[string]USSDNetwork) (map[string]USSDGateway, error) {
	out := make(map[string]USSDGateway, len(in))
	for name, g := range in {
		gw := USSDGateway{Networks: map[string]string{}}
		for network, code := range g.Networks {
			if code == nil {
				gw.Unconfirmed = append(gw.Unconfirmed, network)
				continue
			}
			if _, ok := served[network]; !ok {
				return nil, fmt.Errorf("packs: ussd gateway %s has a code for %s, a network the block doesn't serve", name, network)
			}
			if other, dup := gw.Networks[*code]; dup {
				return nil, fmt.Errorf("packs: ussd gateway %s gives code %s to both %s and %s", name, *code, other, network)
			}
			gw.Networks[*code] = network
		}
		slices.Sort(gw.Unconfirmed)
		out[name] = gw
	}
	return out, nil
}

// parseCards checks what the schema can't: each provider once, its rail
// one of the pack's card rails, and a rate exactly when VASPRO adds the
// fee (null until finance supplies it, task 9.7b).
func parseCards(jp jsonPack, rails []Rail) (*Cards, error) {
	if jp.Cards == nil {
		return nil, nil
	}
	out := &Cards{}
	seen := map[string]bool{}
	for _, p := range jp.Cards.Providers {
		if seen[p.Code] {
			return nil, fmt.Errorf("packs: card provider %s listed twice", p.Code)
		}
		seen[p.Code] = true
		var rail *Rail
		for i := range rails {
			if rails[i].Code == p.Rail {
				rail = &rails[i]
			}
		}
		if rail == nil || rail.Kind != "card" {
			return nil, fmt.Errorf("packs: card provider %s's rail %s isn't one of the pack's card rails", p.Code, p.Rail)
		}
		if (p.FeeBPS == nil) != (p.FeeFixedMinor == nil) {
			return nil, fmt.Errorf("packs: card provider %s's fee needs both its rate and its fixed part, or neither", p.Code)
		}
		if p.ProviderAddsFee && p.FeeBPS != nil {
			return nil, fmt.Errorf("packs: card provider %s adds its own fee, so it has no rate here", p.Code)
		}
		out.Providers = append(out.Providers, CardProvider{Code: p.Code, Rail: p.Rail, ProviderAddsFee: p.ProviderAddsFee,
			FeeBPS: p.FeeBPS, FeeFixedMinor: p.FeeFixedMinor})
	}
	return out, nil
}

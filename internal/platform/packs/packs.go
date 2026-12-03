// Package packs loads and validates country packs (data model D-09;
// ROADMAP Stage A item A6): versioned, per-country rules, never in code.
package packs

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	// APITopups are the guardrails on live API top-ups (task 8.2c-2); nil
	// when the country takes none.
	APITopups *APITopups
}

// APITopups bounds live top-ups an API client starts (OQ-38): at most
// MaxAmountMinor each, and PerHour per account in a rolling hour.
type APITopups struct {
	MaxAmountMinor int64
	PerHour        int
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
	return &Pack{
		APITopups:   apiTopups,
		Ledger:      Ledger{ReversalFinanceLeadMinor: jp.Ledger.ReversalFinanceLeadMinor},
		Rails:       rails,
		KYB:         kyb,
		OptOut:      optOut,
		SMS:         sms,
		RateCards:   rateCards,
		Services:    services,
		Version:     jp.Version,
		CountryCode: jp.CountryCode,
		Currency:    money.Currency{Code: jp.Currency.Code, Exponent: jp.Currency.Exponent},
		Timezone:    jp.Timezone,
		DataRegion:  jp.DataRegion,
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

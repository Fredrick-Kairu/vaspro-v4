package packs_test

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/money"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
)

const (
	realSchemaPath = "../../../packs/schema.json"
	realKEPackPath = "../../../packs/ke/pack.yaml"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-only, path is always a fixture constant passed by the test itself
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	return data
}

func TestParse_RealKEPack_ParsesCleanly(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	pack := readFile(t, realKEPackPath)

	p, err := packs.Parse(schema, pack)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if p.Version != "0" {
		t.Errorf("Version = %q, want %q", p.Version, "0")
	}
	if p.CountryCode != "KE" {
		t.Errorf("CountryCode = %q, want %q", p.CountryCode, "KE")
	}
	if p.Currency != money.KES {
		t.Errorf("Currency = %+v, want %+v", p.Currency, money.KES)
	}
	if p.Numbering.CountryCode != "254" || p.Numbering.TrunkPrefix != "0" || p.Numbering.NationalSignificantNumberLength != 9 {
		t.Errorf("Numbering = %+v, unexpected", p.Numbering)
	}
	if p.Tax.VATRateBasisPoints != 1600 || !p.Tax.VATInclusiveByDefault {
		t.Errorf("Tax = %+v, unexpected", p.Tax)
	}
	if p.SendWindows.Promotional.Start != "08:00" || p.SendWindows.Promotional.End != "20:00" || p.SendWindows.Promotional.Timezone != "Africa/Nairobi" {
		t.Errorf("SendWindows.Promotional = %+v, unexpected", p.SendWindows.Promotional)
	}
}

// A new account takes its time zone and data residency tag from its
// country's pack (task 2.2a).
func TestParse_RealKEPack_HasTenantDefaults(t *testing.T) {
	p, err := packs.Parse(readFile(t, realSchemaPath), readFile(t, realKEPackPath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Timezone != "Africa/Nairobi" || p.DataRegion != "ke" {
		t.Errorf("Timezone = %q, DataRegion = %q, want Africa/Nairobi and ke", p.Timezone, p.DataRegion)
	}
}

// Each service's minimum tier and availability in the country (task
// 2.4, OQ-06): KE lists the requirements' tier table.
func TestParse_RealKEPack_HasServiceRules(t *testing.T) {
	p, err := packs.Parse(readFile(t, realSchemaPath), readFile(t, realKEPackPath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		"sms": "starter", "surveys": "starter", "ussd": "starter",
		"whatsapp": "business", "rewards": "business",
		"payouts": "financial", "collections": "financial",
	}
	if len(p.Services) != len(want) {
		t.Fatalf("got %d services, want %d: %+v", len(p.Services), len(want), p.Services)
	}
	for code, tier := range want {
		rule, ok := p.Services[code]
		if !ok || rule.MinTier != tier || !rule.Enabled {
			t.Errorf("%s: got %+v, want min tier %s, enabled", code, rule, tier)
		}
	}
}

// KYB's registry and tax ID name are country rules (task 2.7).
func TestParse_RealKEPack_HasKYB(t *testing.T) {
	p, err := packs.Parse(readFile(t, realSchemaPath), readFile(t, realKEPackPath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.KYB == nil || p.KYB.Registry != "BRS" || p.KYB.TaxIDLabel != "KRA PIN" {
		t.Fatalf("KYB = %+v, want BRS and KRA PIN", p.KYB)
	}
	if want := []string{"incorporation_cert", "tax_certificate", "proof_of_address"}; !slices.Equal(p.KYB.RequiredDocuments, want) {
		t.Fatalf("required documents %v, want %v (task 2.8)", p.KYB.RequiredDocuments, want)
	}
}

func TestParse_ServiceRule_EnabledDefaultsToTrueAndTierIsChecked(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	base = base[:strings.Index(base, "\nservices:")]

	p, err := packs.Parse(schema, []byte(base+"\nservices:\n  sms:\n    min_tier: business\n  ussd:\n    min_tier: starter\n    enabled: false\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r := p.Services["sms"]; r.MinTier != "business" || !r.Enabled {
		t.Errorf("sms: %+v, want business and enabled by default", r)
	}
	if r := p.Services["ussd"]; r.Enabled {
		t.Errorf("ussd: %+v, want disabled", r)
	}
	if _, err := packs.Parse(schema, []byte(base+"\nservices:\n  sms:\n    min_tier: platinum\n")); err == nil {
		t.Error("a tier that doesn't exist was accepted")
	}
}

// TestParse_DataRegion_OnlyAHostedRegion covers task 2.10: a pack can
// only start accounts in a region the schema lists as hosted.
func TestParse_DataRegion_OnlyAHostedRegion(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	ke := string(readFile(t, realKEPackPath))
	for _, region := range []string{"mars", "KE", ""} {
		pack := strings.Replace(ke, "\ndata_region: ke\n", "\ndata_region: \""+region+"\"\n", 1)
		if pack == ke {
			t.Fatal("the KE pack no longer has the line this test replaces")
		}
		if _, err := packs.Parse(schema, []byte(pack)); err == nil {
			t.Errorf("data_region %q was accepted", region)
		}
	}
}

func TestParse_MissingRequiredField_RejectedWithClearError(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	pack := readFile(t, "testdata/missing_currency.yaml")

	_, err := packs.Parse(schema, pack)
	if err == nil {
		t.Fatal("expected an error for a pack missing a required field")
	}
	if !strings.Contains(err.Error(), "currency") {
		t.Fatalf("expected the error to name the missing field 'currency', got: %v", err)
	}
}

func TestParse_WrongType_Rejected(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	pack := readFile(t, "testdata/wrong_type.yaml")

	_, err := packs.Parse(schema, pack)
	if err == nil {
		t.Fatal("expected an error for a field with the wrong type")
	}
}

func TestParse_MalformedYAML_ErrorsWithoutPanic(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	pack := readFile(t, "testdata/malformed.yaml")

	_, err := packs.Parse(schema, pack)
	if err == nil {
		t.Fatal("expected an error for malformed YAML")
	}
}

func TestParse_InvalidSchemaJSON_Errors(t *testing.T) {
	_, err := packs.Parse([]byte("{not valid json"), readFile(t, realKEPackPath))
	if err == nil {
		t.Fatal("expected an error for an invalid schema document")
	}
}

func TestLoad_ReadsFromDisk(t *testing.T) {
	p, err := packs.Load(realSchemaPath, realKEPackPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.CountryCode != "KE" {
		t.Fatalf("CountryCode = %q, want KE", p.CountryCode)
	}
}

func TestLoad_MissingFile_Errors(t *testing.T) {
	_, err := packs.Load(realSchemaPath, "testdata/does-not-exist.yaml")
	if err == nil {
		t.Fatal("expected an error for a missing pack file")
	}
}

func TestLoadPinned_CorrectVersion_Succeeds(t *testing.T) {
	p, err := packs.LoadPinned(realSchemaPath, realKEPackPath, "0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Version != "0" {
		t.Fatalf("Version = %q, want %q", p.Version, "0")
	}
}

func TestLoadPinned_WrongVersion_FailsWithBothVersionsNamed(t *testing.T) {
	_, err := packs.LoadPinned(realSchemaPath, realKEPackPath, "99")
	if err == nil {
		t.Fatal("expected an error when the wanted version doesn't match")
	}
	if !strings.Contains(err.Error(), "99") || !strings.Contains(err.Error(), "0") {
		t.Fatalf("expected the error to name both the wanted (99) and actual (0) versions, got: %v", err)
	}
}

// TestParse_VATEffectiveFrom covers task 3.5 (OQ-16): the VAT rate
// carries the date it applies from, so the ledger's tax_rates hold its
// history; a pack without one, or with a malformed one, is refused.
func TestParse_VATEffectiveFrom(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	ke := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(ke))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC); !p.Tax.VATEffectiveFrom.Equal(want) {
		t.Errorf("VATEffectiveFrom = %s, want %s", p.Tax.VATEffectiveFrom, want)
	}
	const line = "\n  vat_effective_from: \"2026-01-01\"\n"
	if !strings.Contains(ke, line) {
		t.Fatal("the KE pack no longer has the line this test replaces")
	}
	for name, replacement := range map[string]string{
		"missing":       "\n",
		"not a date":    "\n  vat_effective_from: \"soon\"\n",
		"a date-time":   "\n  vat_effective_from: \"2026-01-01T00:00:00Z\"\n",
		"an impossible": "\n  vat_effective_from: \"2026-02-30\"\n",
	} {
		if _, err := packs.Parse(schema, []byte(strings.Replace(ke, line, replacement, 1))); err == nil {
			t.Errorf("%s vat_effective_from was accepted", name)
		}
	}
}

// The finance-lead threshold for reversals is a country rule (task 3.7,
// OQ-18): KES 2,000 in Kenya. A pack without one leaves it nil, which
// the ledger reads as "every reversal needs a finance lead".
func TestParse_ReversalFinanceLeadThreshold(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	p, err := packs.Parse(schema, readFile(t, realKEPackPath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Ledger.ReversalFinanceLeadMinor == nil || *p.Ledger.ReversalFinanceLeadMinor != 200000 {
		t.Fatalf("KE reversal threshold = %v, want 200000 (KES 2,000)", p.Ledger.ReversalFinanceLeadMinor)
	}

	base := string(readFile(t, realKEPackPath))
	i := strings.Index(base, "\nledger:")
	if i < 0 {
		t.Fatal("KE pack has no ledger block")
	}
	without := base[:i] + base[i+len("\nledger:\n  reversal_finance_lead_minor: 200000"):]
	p, err = packs.Parse(schema, []byte(without))
	if err != nil {
		t.Fatalf("a pack without a ledger block: %v", err)
	}
	if p.Ledger.ReversalFinanceLeadMinor != nil {
		t.Fatalf("threshold = %v with no ledger block, want nil", *p.Ledger.ReversalFinanceLeadMinor)
	}

	for _, bad := range []string{"0", "-5", "12.5", `"2000"`} {
		if _, err := packs.Parse(schema, []byte(strings.Replace(base, "reversal_finance_lead_minor: 200000", "reversal_finance_lead_minor: "+bad, 1))); err == nil {
			t.Errorf("threshold %s accepted, want refused", bad)
		}
	}
}

// TestParse_Rails (task 4.3): KE's M-Pesa is its top-up rail; a rail
// with a capability §7 doesn't list, an unknown kind, or a second top-up
// rail is refused.
func TestParse_Rails(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	p, err := packs.Parse(schema, readFile(t, realKEPackPath))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// M-Pesa, then the card providers' rails (task 9.7b), none of them a
	// top-up paybill.
	if len(p.Rails) != 4 {
		t.Fatalf("KE rails = %+v, want mpesa_ke and three card rails", p.Rails)
	}
	for _, card := range p.Rails[1:] {
		if card.Kind != "card" || card.VASPROTopups || !strings.HasPrefix(card.Code, "card_") {
			t.Fatalf("card rail %+v", card)
		}
	}
	r := p.Rails[0]
	if r.Code != "mpesa_ke" || r.Kind != "mobile_money" || r.Status != "live" || !r.VASPROTopups ||
		!slices.Contains(r.Capabilities, "stk") || !slices.Contains(r.Capabilities, "c2b") {
		t.Fatalf("KE rail = %+v", r)
	}
	if top, ok := p.TopupRail(); !ok || top.Code != "mpesa_ke" {
		t.Fatalf("KE top-up rail = %+v, %v", top, ok)
	}

	base := string(readFile(t, realKEPackPath))
	if !strings.Contains(base, "    vaspro_topups: true\n") {
		t.Fatal("KE pack's rail block has changed shape; update this test")
	}
	second := strings.Replace(base, "    vaspro_topups: true\n", "    vaspro_topups: true\n  - code: airtel_money_ke\n    kind: mobile_money\n    capabilities: [stk]\n    status: live\n    vaspro_topups: true\n", 1)
	for name, bad := range map[string]string{
		"an unknown capability": strings.Replace(base, "capabilities: [stk,", "capabilities: [teleport, stk,", 1),
		"an unknown kind":       strings.Replace(base, "kind: mobile_money", "kind: pigeon", 1),
		"an unknown status":     strings.Replace(base, "status: live", "status: someday", 1),
		"two top-up rails":      second,
	} {
		if bad == base {
			t.Fatalf("%s: the replacement didn't apply", name)
		}
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s accepted, want refused", name)
		}
	}

	i := strings.Index(base, "\nrails:")
	without := base[:i]
	if p, err := packs.Parse(schema, []byte(without)); err != nil || len(p.Rails) != 0 {
		t.Fatalf("a pack with no rails: %+v, %v", p, err)
	} else if _, ok := p.TopupRail(); ok {
		t.Fatal("a pack with no rails has a top-up rail")
	}
}

// TestParse_MobilePrefixesAndOptOut (task 6.0): KE's mobile prefixes
// and opt-out keywords, which contacts reads to normalise numbers and
// recognise STOP; bad entries are refused.
func TestParse_MobilePrefixesAndOptOut(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(p.Numbering.MobilePrefixes, []string{"1", "7"}) {
		t.Errorf("KE mobile prefixes = %v, want [1 7]", p.Numbering.MobilePrefixes)
	}
	if p.OptOut == nil {
		t.Fatal("KE has no opt_out block")
	}
	if p.OptOut.PromotionalRequiresOptIn {
		t.Error("KE requires opt-in for promotional messages; OQ-26 says opt-out")
	}
	if !slices.Equal(p.OptOut.Stop, []string{"STOP"}) || !slices.Equal(p.OptOut.Start, []string{"START"}) {
		t.Errorf("KE keywords stop=%v start=%v", p.OptOut.Stop, p.OptOut.Start)
	}

	cut := func(block string) string {
		i := strings.Index(base, block)
		if i < 0 {
			t.Fatalf("KE pack has no %q", block)
		}
		j := strings.Index(base[i+1:], "\n\n")
		return base[:i] + base[i+1+j:]
	}
	p, err = packs.Parse(schema, []byte(cut("\nopt_out:")))
	if err != nil || p.OptOut != nil {
		t.Fatalf("a pack without opt_out: %v, %+v", err, p.OptOut)
	}

	for name, bad := range map[string][2]string{
		"no mobile prefixes":         {`mobile_prefixes: ["1", "7"]`, `mobile_prefixes: []`},
		"a prefix that isn't digits": {`mobile_prefixes: ["1", "7"]`, `mobile_prefixes: ["1", "7a"]`},
		"a prefix over 4 digits":     {`mobile_prefixes: ["1", "7"]`, `mobile_prefixes: ["12345"]`},
		"a repeated prefix":          {`mobile_prefixes: ["1", "7"]`, `mobile_prefixes: ["7", "7"]`},
		"no stop keyword":            {`stop: ["STOP"]`, `stop: []`},
		"a lower-case keyword":       {`stop: ["STOP"]`, `stop: ["stop"]`},
		"punctuation in a keyword":   {`stop: ["STOP"]`, `stop: ["STOP!"]`},
		"a keyword both ways":        {`start: ["START"]`, `start: ["START", "STOP"]`},
		"opt-in as a string":         {`promotional_requires_opt_in: false`, `promotional_requires_opt_in: "no"`},
	} {
		changed := strings.Replace(base, bad[0], bad[1], 1)
		if changed == base {
			t.Fatalf("%s: the KE pack has no %q to change", name, bad[0])
		}
		if _, err := packs.Parse(schema, []byte(changed)); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// TestParse_SMS: the sms block (task 7.3, data model §11): validity,
// whether expired messages are charged, the sender IDs VASPRO sends on,
// and how many hand-offs a message gets.
func TestParse_SMS(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.SMS == nil {
		t.Fatal("KE has no sms block")
	}
	if p.SMS.Validity != 48*time.Hour || p.SMS.ExpiredBillable || p.SMS.HandoffAttempts != 5 {
		t.Errorf("KE sms = %+v, want 48h, expired not billable, 5 hand-offs", p.SMS)
	}
	if !slices.Equal(p.SMS.SenderIDs, []string{"VASPRO"}) {
		t.Errorf("KE sender IDs = %v", p.SMS.SenderIDs)
	}

	i := strings.Index(base, "\nsms:")
	if i < 0 {
		t.Fatal("KE pack has no sms block")
	}
	j := strings.Index(base[i+1:], "\n\n")
	if p, err = packs.Parse(schema, []byte(base[:i]+base[i+1+j:])); err != nil || p.SMS != nil {
		t.Fatalf("a pack without sms: %v, %+v", err, p.SMS)
	}

	for name, bad := range map[string][2]string{
		"validity not a duration":      {`validity: "48h"`, `validity: "two days"`},
		"validity of zero":             {`validity: "48h"`, `validity: "0h"`},
		"validity over 7 days":         {`validity: "48h"`, `validity: "169h"`},
		"expired billable as a string": {`expired_billable: false`, `expired_billable: "no"`},
		"no sender IDs":                {`sender_ids: ["VASPRO"]`, `sender_ids: []`},
		"a sender ID of 12":            {`sender_ids: ["VASPRO"]`, `sender_ids: ["VASPRO123456"]`},
		"a sender ID with a symbol":    {`sender_ids: ["VASPRO"]`, `sender_ids: ["VAS@PRO"]`},
		"a sender ID twice":            {`sender_ids: ["VASPRO"]`, `sender_ids: ["VASPRO", "vaspro"]`},
		"no hand-offs":                 {`handoff_attempts: 5`, `handoff_attempts: 0`},
		"11 hand-offs":                 {`handoff_attempts: 5`, `handoff_attempts: 11`},
	} {
		changed := strings.Replace(base, bad[0], bad[1], 1)
		if changed == base {
			t.Fatalf("%s: the KE pack has no %q to change", name, bad[0])
		}
		if _, err := packs.Parse(schema, []byte(changed)); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// TestParse_SMSDeliveryReports: what the sms block says about delivery
// reports (task 7.9, OQ-28): whether a failure with no known reason is
// charged, the waits before a refused submission is handed off again,
// the stat/err → DLR- reasons and the err codes never retried. KE's
// tables are empty until operators give their codes.
func TestParse_SMSDeliveryReports(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 45 * time.Minute}
	if !p.SMS.BillUnknownFailure || !slices.Equal(p.SMS.ResubmitBackoff, want) || len(p.SMS.DLRReasons) != 0 || len(p.SMS.PermanentErrors) != 0 {
		t.Fatalf("KE = %+v", p.SMS)
	}

	tables := "  dlr_reasons: []\n  permanent_errors: []\n"
	if !strings.Contains(base, tables) {
		t.Fatal("the KE pack's DLR tables aren't written as the test expects")
	}
	with := func(reasons, permanent string) string {
		return strings.Replace(base, tables, "  dlr_reasons:"+reasons+"\n  permanent_errors:"+permanent+"\n", 1)
	}
	p, err = packs.Parse(schema, []byte(with(`
    - {stat: UNDELIV, code: DLR-7003}
    - {network: SAFARICOM, err: "001", code: DLR-7001}
    - {network: SAFARICOM, stat: REJECTD, err: "069", code: DLR-7020}`, `
    - {err: "001"}
    - {network: AIRTEL_KE, err: "0B"}`)))
	if err != nil {
		t.Fatalf("filled tables: %v", err)
	}
	if got := p.SMS.DLRReasons; len(got) != 3 || got[0] != (packs.DLRReason{Stat: "UNDELIV", Code: "DLR-7003"}) ||
		got[2] != (packs.DLRReason{Network: "SAFARICOM", Stat: "REJECTD", Err: "069", Code: "DLR-7020"}) {
		t.Fatalf("reasons = %+v", got)
	}
	if got := p.SMS.PermanentErrors; len(got) != 2 || got[1] != (packs.PermanentError{Network: "AIRTEL_KE", Err: "0B"}) {
		t.Fatalf("permanent = %+v", got)
	}

	for name, changed := range map[string]string{
		"bill_unknown_failure missing":  strings.Replace(base, "  bill_unknown_failure: true\n", "", 1),
		"bill_unknown_failure a string": strings.Replace(base, "bill_unknown_failure: true", `bill_unknown_failure: "yes"`, 1),
		"no backoff":                    strings.Replace(base, `resubmit_backoff: ["1m", "5m", "15m", "45m"]`, `resubmit_backoff: []`, 1),
		"a backoff not a duration":      strings.Replace(base, `"45m"`, `"soon"`, 1),
		"a backoff of zero":             strings.Replace(base, `"45m"`, `"0m"`, 1),
		"a backoff over a day":          strings.Replace(base, `"45m"`, `"25h"`, 1),
		"a reason with neither stat nor err": with(`
    - {network: SAFARICOM, code: DLR-7001}`, ` []`),
		"a reason code not DLR-": with(`
    - {stat: UNDELIV, code: RTE-6001}`, ` []`),
		"a stat in lower case": with(`
    - {stat: undeliv, code: DLR-7003}`, ` []`),
		"one reason twice": with(`
    - {stat: UNDELIV, code: DLR-7003}
    - {stat: UNDELIV, code: DLR-7001}`, ` []`),
		"an unknown field": with(`
    - {stat: UNDELIV, code: DLR-7003, billable: true}`, ` []`),
		"a permanent error with no err": with(` []`, `
    - {network: SAFARICOM}`),
		"a permanent error twice": with(` []`, `
    - {err: "001"}
    - {err: "001"}`),
	} {
		if changed == base {
			t.Fatalf("%s: nothing changed", name)
		}
		if _, err := packs.Parse(schema, []byte(changed)); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// TestParse_RateCards: the standard rate cards the ledger syncs (task
// 7.6, answered 24 Nov): how many tokens one event uses, per service and
// optionally operator and variant, from a date.
func TestParse_RateCards(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	want := []packs.RateCard{{Service: "sms", TokensPerEvent: "1", EffectiveFrom: jan}}
	// USSD's per-session rates, one per network (task 11.0).
	for _, op := range []string{"SAFARICOM", "AIRTEL_KE", "TELKOM_KE"} {
		want = append(want, packs.RateCard{Service: "ussd", Operator: op, TokensPerEvent: "1", EffectiveFrom: jan})
	}
	if !slices.Equal(p.RateCards, want) {
		t.Fatalf("KE rate cards = %+v, want %+v", p.RateCards, want)
	}

	card := "  - service: sms\n    tokens_per_event: \"1\"\n    effective_from: \"2026-01-01\"\n"
	if !strings.Contains(base, card) {
		t.Fatalf("the KE pack's rate card isn't written as the test expects")
	}
	extra := func(c string) string { return strings.Replace(base, card, card+c, 1) }
	ok := extra("  - service: sms\n    operator: AIRTEL_KE\n    variant: promotional\n    tokens_per_event: \"0.5\"\n    effective_from: \"2026-02-01\"\n")
	p, err = packs.Parse(schema, []byte(ok))
	if err != nil || len(p.RateCards) != len(want)+1 || p.RateCards[1] != (packs.RateCard{Service: "sms", Operator: "AIRTEL_KE", Variant: "promotional", TokensPerEvent: "0.5", EffectiveFrom: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}) {
		t.Fatalf("an operator and variant card: %+v, %v", p.RateCards, err)
	}

	for name, bad := range map[string]string{
		"zero tokens":           strings.Replace(base, `tokens_per_event: "1"`, `tokens_per_event: "0"`, 1),
		"zero with decimals":    strings.Replace(base, `tokens_per_event: "1"`, `tokens_per_event: "0.000000"`, 1),
		"seven decimals":        strings.Replace(base, `tokens_per_event: "1"`, `tokens_per_event: "1.0000001"`, 1),
		"tokens as a number":    strings.Replace(base, `tokens_per_event: "1"`, `tokens_per_event: 1`, 1),
		"a negative":            strings.Replace(base, `tokens_per_event: "1"`, `tokens_per_event: "-1"`, 1),
		"not a date":            strings.Replace(base, `effective_from: "2026-01-01"`, `effective_from: "2026-02-30"`, 1),
		"an unknown variant":    extra("  - service: sms\n    variant: bulk\n    tokens_per_event: \"1\"\n    effective_from: \"2026-03-01\"\n"),
		"a service in capitals": strings.Replace(base, "  - service: sms\n", "  - service: SMS\n", 1),
		"the same card twice":   extra(card),
		"an unknown field":      extra("  - service: sms\n    smsc: X\n    tokens_per_event: \"1\"\n    effective_from: \"2026-03-01\"\n"),
	} {
		if bad == base {
			t.Fatalf("%s: nothing changed", name)
		}
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
}

// TestParse_APITopups: KE's guardrails on live API top-ups (task 8.2c-2,
// OQ-38): a per-request maximum and a rate limit per account.
func TestParse_APITopups(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	p, err := packs.Parse(schema, readFile(t, realKEPackPath))
	if err != nil {
		t.Fatal(err)
	}
	if p.APITopups == nil || p.APITopups.MaxAmountMinor != 15000000 || p.APITopups.PerHour != 10 {
		t.Fatalf("KE's API top-up guardrails %+v", p.APITopups)
	}
	base := string(readFile(t, realKEPackPath))
	const block = "api_topups:\n  max_amount_minor: 15000000\n  per_hour: 10\n"
	if !strings.Contains(base, block) {
		t.Fatal("KE pack's api_topups block has changed shape; update this test")
	}
	without, err := packs.Parse(schema, []byte(strings.Replace(base, block, "", 1)))
	if err != nil || without.APITopups != nil {
		t.Fatalf("a pack without the block: %+v, %v", without.APITopups, err)
	}
	for name, bad := range map[string]string{
		"a zero maximum":    strings.Replace(base, "max_amount_minor: 15000000", "max_amount_minor: 0", 1),
		"a maximum in text": strings.Replace(base, "max_amount_minor: 15000000", `max_amount_minor: "150000.00"`, 1),
		"no rate limit":     strings.Replace(base, "  per_hour: 10\n", "", 1),
		"a zero rate limit": strings.Replace(base, "per_hour: 10", "per_hour: 0", 1),
		"an unknown field":  strings.Replace(base, "per_hour: 10", "per_hour: 10\n  per_day: 50", 1),
	} {
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestParse_Billing: KE's billing rules (task 9.0, OQ-45): payment terms,
// the dunning schedule, no automatic suspension, the number prefixes,
// eTIMS, and KRA item codes left as placeholders until finance supplies
// them.
func TestParse_Billing(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	b := p.Billing
	if b == nil {
		t.Fatal("KE has no billing block")
	}
	want := packs.Billing{
		PaymentTermsDays: 7,
		Dunning: packs.Dunning{
			ReminderBeforeDays: 3, ReminderAfterDays: 3, FinalNoticeDays: 7, SuspendAfterDays: 14,
		},
		AutoSuspend:        false,
		InvoicePrefix:      "VKE-INV-",
		CreditNotePrefix:   "VKE-CN-",
		TopupRequestPrefix: "VKE-TR-",
		ETIMS:              true,
		ItemCodes:          map[string]string{},
	}
	if b.PaymentTermsDays != want.PaymentTermsDays || b.Dunning != want.Dunning || b.AutoSuspend ||
		b.InvoicePrefix != want.InvoicePrefix || b.CreditNotePrefix != want.CreditNotePrefix || b.TopupRequestPrefix != want.TopupRequestPrefix || !b.ETIMS {
		t.Fatalf("KE billing %+v", *b)
	}
	for _, line := range packs.BillingRevenueLines {
		if code, ok := b.ItemCode(line); ok {
			t.Errorf("KE's item code for %s is %q; finance hasn't supplied it", line, code)
		}
	}

	const block = "  item_codes:\n    sms: null\n"
	if !strings.Contains(base, block) {
		t.Fatal("KE pack's billing block has changed shape; update this test")
	}
	withCode, err := packs.Parse(schema, []byte(strings.Replace(base, "    sms: null", `    sms: "4321000100"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if code, ok := withCode.Billing.ItemCode("sms"); !ok || code != "4321000100" {
		t.Fatalf("a supplied item code: %q, %v", code, ok)
	}

	start := strings.Index(base, "billing:\n")
	end := strings.Index(base[start:], "\n\n")
	if start < 0 || end < 0 {
		t.Fatal("KE pack's billing block isn't followed by a blank line; update this test")
	}
	without, err := packs.Parse(schema, []byte(base[:start]+base[start+end+2:]))
	if err != nil || without.Billing != nil {
		t.Fatalf("a pack without the block: %+v, %v", without, err)
	}

	for name, bad := range map[string]string{
		"zero payment terms":               strings.Replace(base, "payment_terms_days: 7", "payment_terms_days: 0", 1),
		"no reminder before":               strings.Replace(base, "reminder_before_days: 3", "reminder_before_days: 0", 1),
		"final notice before reminder":     strings.Replace(base, "final_notice_days: 7", "final_notice_days: 3", 1),
		"suspension before final":          strings.Replace(base, "suspend_after_days: 14", "suspend_after_days: 7", 1),
		"auto_suspend as text":             strings.Replace(base, "auto_suspend: false", `auto_suspend: "no"`, 1),
		"a lower-case prefix":              strings.Replace(base, `invoice_prefix: "VKE-INV-"`, `invoice_prefix: "vke-inv-"`, 1),
		"one prefix for both":              strings.Replace(base, `credit_note_prefix: "VKE-CN-"`, `credit_note_prefix: "VKE-INV-"`, 1),
		"a top-up request's prefix reused": strings.Replace(base, `topup_request_prefix: "VKE-TR-"`, `topup_request_prefix: "VKE-CN-"`, 1),
		"no top-up request prefix":         strings.Replace(base, "  topup_request_prefix: \"VKE-TR-\"\n", "", 1),
		"an unknown revenue line":          strings.Replace(base, "    sms: null", "    sms: null\n    airtime: null", 1),
		"a revenue line missing":           strings.Replace(base, "    sms: null\n", "", 1),
		"an item code that isn't digits":   strings.Replace(base, "    sms: null", `    sms: "SMS-01"`, 1),
		"an unknown field":                 strings.Replace(base, "auto_suspend: false", "auto_suspend: false\n  grace_days: 3", 1),
	} {
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestParse_Applications: applications for sender IDs, shortcodes and
// USSD codes (task 10.0, OQ-53): the networks and documents per kind,
// the payment window, the staff SLAs in working days and the renewal
// notice. KE's values are pending ops' and finance's confirmation.
func TestParse_Applications(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Applications
	if a == nil {
		t.Fatal("KE has no applications block")
	}
	if a.PaymentWindowDays != 7 || a.RenewalNoticeDays != 30 {
		t.Fatalf("KE's window and renewal notice: %+v", *a)
	}
	wantSLA := packs.ApplicationSLA{
		Sourcing: packs.SLAStep{WarnWorkingDays: 2, BreachWorkingDays: 3},
		Applying: packs.SLAStep{WarnWorkingDays: 7, BreachWorkingDays: 10},
	}
	if a.SLA != wantSLA {
		t.Fatalf("KE's SLAs %+v", a.SLA)
	}
	codes := []string{"SAFARICOM", "AIRTEL_KE", "TELKOM_KE"}
	for kind, want := range map[string]packs.ApplicationKind{
		"sender_id": {Networks: append(slices.Clone(codes), "EQUITEL"), RequiredDocuments: []string{"incorporation_cert", "authorisation_letter"}},
		"shortcode": {Networks: codes, RequiredDocuments: []string{"incorporation_cert"}},
		"ussd_code": {Networks: codes, RequiredDocuments: []string{"incorporation_cert"}},
	} {
		got, ok := a.Kind(kind)
		if !ok || !slices.Equal(got.Networks, want.Networks) || !slices.Equal(got.RequiredDocuments, want.RequiredDocuments) {
			t.Errorf("KE's %s: %+v, %v; want %+v", kind, got, ok, want)
		}
	}
	if _, ok := a.Kind("keyword"); ok {
		t.Error("a kind the pack doesn't list was found")
	}

	start := strings.Index(base, "applications:\n")
	end := strings.Index(base[start:], "\n\n")
	if start < 0 || end < 0 {
		t.Fatal("KE pack's applications block isn't followed by a blank line; update this test")
	}
	without, err := packs.Parse(schema, []byte(base[:start]+base[start+end+2:]))
	if err != nil || without.Applications != nil {
		t.Fatalf("a pack without the block: %+v, %v", without, err)
	}
	onlySenderIDs, err := packs.Parse(schema, []byte(strings.Replace(base,
		"    shortcode:\n      networks: [SAFARICOM, AIRTEL_KE, TELKOM_KE]\n      required_documents: [incorporation_cert]\n", "", 1)))
	if err != nil {
		t.Fatalf("a country without shortcodes: %v", err)
	}
	if _, ok := onlySenderIDs.Applications.Kind("shortcode"); ok {
		t.Error("a country without shortcodes offers them")
	}

	kinds := strings.Index(base, "  kinds:\n")
	if kinds < start || kinds > start+end {
		t.Fatal("KE pack's applications block has no kinds, or they aren't last; update this test")
	}
	noKinds := base[:kinds] + "  kinds: {}" + base[start+end:]

	for name, bad := range map[string]string{
		"no kinds":                   noKinds,
		"no payment window":          strings.Replace(base, "payment_window_days: 7", "payment_window_days: 0", 1),
		"no renewal notice":          strings.Replace(base, "renewal_notice_days: 30", "renewal_notice_days: 0", 1),
		"a warning at the breach":    strings.Replace(base, "warn_working_days: 2", "warn_working_days: 3", 1),
		"a warning after the breach": strings.Replace(base, "warn_working_days: 7", "warn_working_days: 11", 1),
		"no applying SLA":            strings.Replace(base, "    applying: {warn_working_days: 7, breach_working_days: 10}\n", "", 1),
		"an unknown kind":            strings.Replace(base, "    ussd_code:\n", "    keyword:\n      networks: [SAFARICOM]\n      required_documents: []\n    ussd_code:\n", 1),
		"no networks":                strings.Replace(base, "networks: [SAFARICOM, AIRTEL_KE, TELKOM_KE, EQUITEL]", "networks: []", 1),
		"a network twice":            strings.Replace(base, "networks: [SAFARICOM, AIRTEL_KE, TELKOM_KE, EQUITEL]", "networks: [SAFARICOM, SAFARICOM]", 1),
		"a lower-case network":       strings.Replace(base, "networks: [SAFARICOM, AIRTEL_KE, TELKOM_KE, EQUITEL]", "networks: [safaricom]", 1),
		"an unknown document":        strings.Replace(base, "required_documents: [incorporation_cert, authorisation_letter]", "required_documents: [utility_bill]", 1),
		"a document twice":           strings.Replace(base, "required_documents: [incorporation_cert, authorisation_letter]", "required_documents: [incorporation_cert, incorporation_cert]", 1),
		"an unknown field":           strings.Replace(base, "payment_window_days: 7", "payment_window_days: 7\n  deposit_minor: 100", 1),
	} {
		if bad == base {
			t.Fatalf("%s: the replacement found nothing; update this test", name)
		}
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestParse_Cards: card providers' fee rules (task 9.7b, OQ-51): the
// client pays the fee; Paystack adds its own at checkout, DPO and
// Pesapal take a final amount, so VASPRO adds theirs from the pack's
// rate, null until finance supplies it. Each provider has a card rail.
func TestParse_Cards(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if p.Cards == nil || len(p.Cards.Providers) != 3 {
		t.Fatalf("KE's card providers %+v", p.Cards)
	}
	for _, code := range []string{"dpo", "pesapal", "paystack"} {
		c, ok := p.Cards.Provider(code)
		if !ok || c.Rail != "card_"+code {
			t.Fatalf("%s: %+v, %v", code, c, ok)
		}
		if r, ok := railOf(p, c.Rail); !ok || r.Kind != "card" {
			t.Fatalf("%s's rail %+v, %v", code, r, ok)
		}
	}
	if c, _ := p.Cards.Provider("paystack"); !c.ProviderAddsFee {
		t.Fatal("Paystack adds its own fee")
	}
	// DPO's rate isn't known yet: no fee can be worked out.
	if _, ok := p.Cards.Fee("dpo", 100000); ok {
		t.Fatal("a fee from a rate finance hasn't supplied")
	}
	if fee, ok := p.Cards.Fee("paystack", 100000); !ok || fee != 0 {
		t.Fatalf("Paystack's fee on top: %d, %v; want 0, the provider adds it", fee, ok)
	}
	const dpo = "    provider_adds_fee: false\n    fee_bps: null\n    fee_fixed_minor: null\n"
	if !strings.Contains(base, "  - code: dpo\n    rail: card_dpo\n"+dpo) {
		t.Fatal("KE pack's dpo entry has changed shape; update this test")
	}
	withRate, err := packs.Parse(schema, []byte(strings.Replace(base, "  - code: dpo\n    rail: card_dpo\n"+dpo,
		"  - code: dpo\n    rail: card_dpo\n    provider_adds_fee: false\n    fee_bps: 350\n    fee_fixed_minor: 1000\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	// 3.5% of 1,000.01 is 35.00035, rounded up to 35.01, plus 10.00.
	if fee, ok := withRate.Cards.Fee("dpo", 100001); !ok || fee != 4501 {
		t.Fatalf("DPO's fee on 1,000.01: %d, %v; want 4501", fee, ok)
	}
	if _, ok := withRate.Cards.Fee("stripe", 100000); ok {
		t.Fatal("a provider the pack doesn't list")
	}
	without, err := packs.Parse(schema, []byte(base[:strings.Index(base, "\ncards:\n")+1]+base[strings.Index(base, "# End of cards.\n")+len("# End of cards.\n"):]))
	if err != nil {
		t.Fatalf("a pack without cards: %v", err)
	}
	if without.Cards != nil {
		t.Fatalf("a pack without cards: %+v", without.Cards)
	}
	for name, bad := range map[string]string{
		"an unknown provider":           strings.Replace(base, "  - code: pesapal\n", "  - code: stripe\n", 1),
		"a rail the pack doesn't list":  strings.Replace(base, "    rail: card_pesapal\n", "    rail: card_nowhere\n", 1),
		"a rail that isn't a card rail": strings.Replace(base, "    rail: card_pesapal\n", "    rail: mpesa_ke\n", 1),
		"a provider twice":              strings.Replace(base, "  - code: pesapal\n", "  - code: dpo\n", 1),
		"a rate over 100%": strings.Replace(base, "  - code: dpo\n    rail: card_dpo\n"+dpo,
			"  - code: dpo\n    rail: card_dpo\n    provider_adds_fee: false\n    fee_bps: 10001\n    fee_fixed_minor: 0\n", 1),
		"a negative fixed fee": strings.Replace(base, "  - code: dpo\n    rail: card_dpo\n"+dpo,
			"  - code: dpo\n    rail: card_dpo\n    provider_adds_fee: false\n    fee_bps: 350\n    fee_fixed_minor: -1\n", 1),
		"a rate where the provider adds its own": strings.Replace(base, "    provider_adds_fee: true\n    fee_bps: null\n    fee_fixed_minor: null\n",
			"    provider_adds_fee: true\n    fee_bps: 290\n    fee_fixed_minor: 0\n", 1),
		"a rate with no fixed part": strings.Replace(base, "  - code: dpo\n    rail: card_dpo\n"+dpo,
			"  - code: dpo\n    rail: card_dpo\n    provider_adds_fee: false\n    fee_bps: 350\n    fee_fixed_minor: null\n", 1),
	} {
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func railOf(p *packs.Pack, code string) (packs.Rail, bool) {
	for _, r := range p.Rails {
		if r.Code == code {
			return r, true
		}
	}
	return packs.Rail{}, false
}

// TestParse_USSD: USSD here (task 11.0, OQ-59; data model §14): the
// gateways, each network's response budget and session timeout, VASPRO's
// shared parent codes (KE's live list empty until confirmed), channel
// and range fees (null until finance sets them), the low-balance days,
// and a USSD rate card per network. KE's values are placeholders.
func TestParse_USSD(t *testing.T) {
	schema := readFile(t, realSchemaPath)
	base := string(readFile(t, realKEPackPath))
	p, err := packs.Parse(schema, []byte(base))
	if err != nil {
		t.Fatal(err)
	}
	u := p.USSD
	if u == nil {
		t.Fatal("KE has no ussd block")
	}
	if len(u.Gateways) != 1 || u.ScreenChars != 182 || u.ScreenCharsUCS2 != 80 || u.BudgetMargin != 500*time.Millisecond {
		t.Fatalf("KE's gateways, screen and margin: %+v", *u)
	}
	// The gateway's network codes (task 11.2, OQ-60): provisional MCC-MNC
	// codes; EQUITEL's is to confirm from the captures, so it maps nothing.
	for code, want := range map[string]string{"63902": "SAFARICOM", "63903": "AIRTEL_KE", "63907": "TELKOM_KE"} {
		if got, ok := u.GatewayNetwork("vaspro", code); !ok || got != want {
			t.Errorf("vaspro's network %s: %q, %v; want %s", code, got, ok, want)
		}
	}
	for _, code := range []string{"", "63999", "SAFARICOM"} {
		if got, ok := u.GatewayNetwork("vaspro", code); ok {
			t.Errorf("vaspro's network %q found as %s", code, got)
		}
	}
	if _, ok := u.GatewayNetwork("other", "63902"); ok {
		t.Error("a gateway the pack doesn't list found a network")
	}
	if g := u.Gateways["vaspro"]; !slices.Equal(g.Unconfirmed, []string{"EQUITEL"}) {
		t.Errorf("vaspro's unconfirmed networks: %v, want EQUITEL", g.Unconfirmed)
	}
	for _, code := range []string{"SAFARICOM", "AIRTEL_KE", "TELKOM_KE"} {
		n, ok := u.Network(code)
		if !ok || n.ResponseBudget != 5*time.Second || n.SessionTimeout != 180*time.Second {
			t.Errorf("KE's %s: %+v, %v", code, n, ok)
		}
	}
	if _, ok := u.Network("EQUITEL"); ok {
		t.Error("a network the block doesn't list was found")
	}
	if len(u.LiveParentCodes) != 0 || !slices.Equal(u.SandboxParentCodes, []string{"999"}) || u.SelfServiceOpen || u.RangeSize != 10 {
		t.Fatalf("KE's parent codes: %+v", *u)
	}
	if u.FeesIncludeTax {
		t.Fatal("KE's USSD fees include tax before finance has said so")
	}
	if u.SharedChannelFeeMinor != nil || u.ExtensionRangeFeeMinor != nil {
		t.Fatal("KE's fees are set before finance has given them")
	}
	if u.UnavailableMessage == "" || u.LowBalanceDays != 3 || u.SandboxSessionsPerDay != 200 || u.SandboxStepsPerMinute != 60 {
		t.Fatalf("KE's messages and limits: %+v", *u)
	}
	// The pool, the cool-off and the sandbox's cap (task 11.6). A pool of
	// exactly one aligned range is enough.
	if one, err := packs.Parse(schema, []byte(strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 20, to: 29}", 1))); err != nil || one.USSD.ExtensionsTo != 29 {
		t.Fatalf("a pool of one range: %v", err)
	}
	if u.ExtensionsFrom != 10 || u.ExtensionsTo != 999 || u.CooloffDays != 30 || u.SandboxCodesPerTenant != 5 ||
		u.ReleasedMessage != "This service is no longer available." {
		t.Fatalf("KE's pool, cool-off and released message: %+v", *u)
	}

	start := strings.Index(base, "\nussd:\n")
	if start < 0 {
		t.Fatal("KE pack has no top-level ussd block; update this test")
	}
	start++
	end := strings.Index(base[start:], "\n\n")
	if end < 0 {
		t.Fatal("KE pack's ussd block isn't followed by a blank line; update this test")
	}
	without, err := packs.Parse(schema, []byte(base[:start]+base[start+end+2:]))
	if err != nil || without.USSD != nil {
		t.Fatalf("a pack without the block: %+v, %v", without, err)
	}
	priced, err := packs.Parse(schema, []byte(strings.Replace(strings.Replace(base,
		"shared_channel_minor: null", "shared_channel_minor: 150000", 1),
		"live: []", `live: ["309"]`, 1)))
	if err != nil {
		t.Fatalf("a fee and a live parent code: %v", err)
	}
	if f := priced.USSD.SharedChannelFeeMinor; f == nil || *f != 150000 || !slices.Equal(priced.USSD.LiveParentCodes, []string{"309"}) {
		t.Fatalf("the fee and code: %+v", *priced.USSD)
	}

	safaricomRate := "  - service: ussd\n    operator: SAFARICOM\n    tokens_per_event: \"1\"\n    effective_from: \"2026-01-01\"\n"
	for name, bad := range map[string]string{
		"a budget at the timeout":                 strings.Replace(base, `SAFARICOM: {response_budget: "5s", session_timeout: "180s"}`, `SAFARICOM: {response_budget: "180s", session_timeout: "180s"}`, 1),
		"a margin at the budget":                  strings.Replace(base, `budget_margin: "500ms"`, `budget_margin: "5s"`, 1),
		"no margin":                               strings.Replace(base, `budget_margin: "500ms"`, `budget_margin: "0ms"`, 1),
		"a budget in minutes":                     strings.Replace(base, `SAFARICOM: {response_budget: "5s"`, `SAFARICOM: {response_budget: "1m"`, 1),
		"no networks":                             base[:strings.Index(base, "  networks:\n    SAFARICOM")] + "  networks: {}\n" + base[strings.Index(base, "  shared_codes:"):],
		"a lower-case network":                    strings.Replace(base, `    SAFARICOM: {response_budget`, `    safaricom: {response_budget`, 1),
		"a network with no rate":                  strings.Replace(base, safaricomRate, "", 1),
		"only an SMS rate there":                  strings.Replace(base, safaricomRate, strings.Replace(safaricomRate, "service: ussd", "service: sms", 1), 1),
		"an unknown gateway":                      strings.Replace(base, "  gateways:\n    vaspro:", "  gateways:\n    africastalking:", 1),
		"no gateway":                              base[:strings.Index(base, "  gateways:\n    vaspro:")] + "  gateways: {}\n" + base[strings.Index(base, "  screen_chars:"):],
		"a gateway with no networks":              base[:strings.Index(base, "      networks:\n        SAFARICOM")] + "      networks: {}\n" + base[strings.Index(base, "  screen_chars:"):],
		"one code for two networks":               strings.Replace(base, `AIRTEL_KE: "63903"`, `AIRTEL_KE: "63902"`, 1),
		"a code for a network USSD doesn't serve": strings.Replace(base, `EQUITEL: null`, `EQUITEL: "63905"`, 1),
		"a code with a space":                     strings.Replace(base, `SAFARICOM: "63902"`, `SAFARICOM: "639 02"`, 1),
		"a lower-case gateway network":            strings.Replace(base, `SAFARICOM: "63902"`, `safaricom: "63902"`, 1),
		"a short screen":                          strings.Replace(base, "screen_chars: 182", "screen_chars: 20", 1),
		"a UCS-2 screen as long as GSM-7's":       strings.Replace(base, "screen_chars_ucs2: 80", "screen_chars_ucs2: 182", 1),
		"a short UCS-2 screen":                    strings.Replace(base, "screen_chars_ucs2: 80", "screen_chars_ucs2: 9", 1),
		"a parent code with a star":               strings.Replace(base, `sandbox: ["999"]`, `sandbox: ["*999#"]`, 1),
		"a code both live and test":               strings.Replace(base, "live: []", `live: ["999"]`, 1),
		"self-service with no codes":              strings.Replace(base, "self_service_open: false", "self_service_open: true", 1),
		"no range size":                           strings.Replace(base, "range_size: 10", "range_size: 1", 1),
		"a negative fee":                          strings.Replace(base, "shared_channel_minor: null", "shared_channel_minor: -1", 1),
		"no unavailable message":                  strings.Replace(base, `unavailable_message: "This service is not available right now. Please try again later."`, `unavailable_message: ""`, 1),
		"no low-balance days":                     strings.Replace(base, "low_balance_days: 3", "low_balance_days: 0", 1),
		"no sandbox sessions":                     strings.Replace(base, "sandbox_sessions_per_day: 200", "sandbox_sessions_per_day: 0", 1),
		"no simulator steps":                      strings.Replace(base, "sandbox_steps_per_minute: 60", "sandbox_steps_per_minute: 0", 1),
		"simulator steps past 600":                strings.Replace(base, "sandbox_steps_per_minute: 60", "sandbox_steps_per_minute: 601", 1),
		"simulator steps left out":                strings.Replace(base, "  sandbox_steps_per_minute: 60\n", "", 1),
		"an unknown field":                        strings.Replace(base, "screen_chars: 182\n", "screen_chars: 182\n  menu_depth: 9\n", 1),
		"a pool starting at 0":                    strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 0, to: 999}", 1),
		"a pool past 9999":                        strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 10, to: 10000}", 1),
		"a pool backwards":                        strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 999, to: 10}", 1),
		"a pool too small for a range":            strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 11, to: 19}", 1),
		"ten extensions but no aligned range":     strings.Replace(base, "extensions: {from: 10, to: 999}", "extensions: {from: 15, to: 24}", 1),
		"a negative cool-off":                     strings.Replace(base, "cooloff_days: 30", "cooloff_days: -1", 1),
		"a cool-off over a year":                  strings.Replace(base, "cooloff_days: 30", "cooloff_days: 366", 1),
		"no sandbox codes":                        strings.Replace(base, "sandbox_codes_per_tenant: 5", "sandbox_codes_per_tenant: 0", 1),
		"no released message":                     strings.Replace(base, `released_message: "This service is no longer available."`, `released_message: ""`, 1),
		"no word on the fees' tax":                strings.Replace(base, "    prices_include_tax: false", "", 1),
	} {
		if bad == base {
			t.Fatalf("%s: the replacement found nothing; update this test", name)
		}
		if _, err := packs.Parse(schema, []byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

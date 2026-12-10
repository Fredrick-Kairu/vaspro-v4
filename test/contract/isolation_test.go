//go:build contract

package contract

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// The sandbox isolation test (task 8.2a, data model §12): a sandbox
// credential never reaches a real engine, rail or vendor. It walks every
// service's adapters and every operation an API client may call, and
// fails on any it doesn't account for, so a new adapter or a newly opened
// operation has to say how it keeps the environments apart.

// adapterKind is how an adapter file stands with respect to the sandbox.
type adapterKind string

const (
	// internal talks only to VASPRO's own services and infrastructure
	// (gRPC to another service, Redis, ClickHouse): nothing outside.
	internal adapterKind = "internal"
	// split is one side of an environment pair: the live adapter refuses
	// sandbox work and its fake refuses live work, each with a test.
	split adapterKind = "split"
	// dashboardOnly reaches the outside world only from a dashboard
	// session, which is always live; no API client can reach it.
	dashboardOnly adapterKind = "dashboard_only"
	// eventDriven is driven by the service's own consumers, never by an
	// API call; how events reach endpoints by environment is noted.
	eventDriven adapterKind = "event_driven"
)

type adapterRow struct {
	kind adapterKind
	// refusals, for split: "file:TestName" for the tests that show each
	// side refusing the other environment.
	refusals []string
	note     string
}

// adapters is every non-test file in internal/<service>/adapters.
var adapters = map[string]map[string]adapterRow{
	"accounts": {
		"golive.go":        {kind: internal, note: "the ledger and webhooks, asked for the go-live checklist (8.5)"},
		"identity.go":      {kind: internal},
		"kyc.go":           {kind: dashboardOnly, note: "KYC is started from the dashboard (account:manage); no operation takes a client token"},
		"kycfakevendor.go": {kind: dashboardOnly, note: "the fake vendor's client, the same KYC path"},
		"scanner.go":       {kind: internal, note: "clamd, VASPRO's own scanner"},
	},
	"applications": {
		"accounts.go": {kind: internal, note: "access checks, the account's tier and its documents' types (10.2)"},
		"identity.go": {kind: internal, note: "staff and step-up for the ops tickets (10.4)"},
		"billing.go":  {kind: internal, note: "an approved code's setup fee invoice and a lapse's credit note (10.5); live only"},
		"email.go":    {kind: split, refusals: []string{"email_test.go:TestStatusEmail_LiveOnly"}, note: "status emails (10.6): live only; sandbox applications are never emailed"},
	},
	"billing": {
		"accounts.go": {kind: internal, note: "access checks and an account's details for its billing profile (9.2)"},
		"identity.go": {kind: internal, note: "staff, step-up and a creator's email (9.2)"},
		"ledger.go":   {kind: internal, note: "invoices' issue and void postings (9.6); billing is live only"},
		"email.go":    {kind: eventDriven, note: "dunning's reminders (9.8), sent by billing's own sweep for live invoices only; no API call reaches it"},
		"etims.go":    {kind: eventDriven, note: "KRA's eTIMS (9.10a), called by billing's own sweep for live invoices and credit notes only; no API call reaches it"},
		"pdf.go":      {kind: internal, note: "Gotenberg and object storage for billing's PDFs (9.10b), VASPRO's own infrastructure"},
	},
	"contacts": {
		"accounts.go": {kind: internal},
	},
	"identity": {
		"accounts.go": {kind: internal},
		"email.go":    {kind: dashboardOnly, note: "sign-up, sign-in and step-up emails to the dashboard's users"},
		"oidc.go":     {kind: dashboardOnly, note: "Sign in with Google"},
	},
	"ledger": {
		"accounts.go": {kind: internal},
		"identity.go": {kind: internal},
	},
	"messaging": {
		"accounts.go":        {kind: internal},
		"contacts.go":        {kind: internal},
		"identity.go":        {kind: internal},
		"ledger.go":          {kind: internal},
		"limitstore.go":      {kind: internal, note: "Redis"},
		"engine.go":          {kind: split, refusals: []string{"engine_test.go:TestEngine_RefusesSandboxMessages"}},
		"engine_amqp.go":     {kind: split, refusals: []string{"engine_test.go:TestEngine_RefusesSandboxMessages"}, note: "the engine's broker connection"},
		"engine_payloads.go": {kind: split, refusals: []string{"engine_test.go:TestEngine_RefusesSandboxMessages"}, note: "the engine's message bodies"},
		"simulator.go":       {kind: split, refusals: []string{"simulator_test.go:TestSimulator_RefusesLiveMessages"}},
	},
	"payments": {
		"accounts.go": {kind: internal},
		"identity.go": {kind: internal},
		"ledger.go":   {kind: internal},
		"billing.go":  {kind: internal, note: "billing's Pay now links on VASPRO's invoices (9.7-2); live only"},
		"cards.go": {kind: split, refusals: []string{"cards_test.go:TestCardProviders_RefuseTheOtherEnvironment"},
			note: "the card port (9.7b): real providers live only, the fake sandbox only"},
		"cardhttp.go":   {kind: split, refusals: []string{"cards_test.go:TestCardAdapters_ServeLiveOnly"}, note: "the card providers' HTTP calls (9.7b-2)"},
		"paystack.go":   {kind: split, refusals: []string{"cards_test.go:TestCardAdapters_ServeLiveOnly"}, note: "Paystack (9.7b-2): live only"},
		"pesapal.go":    {kind: split, refusals: []string{"cards_test.go:TestCardAdapters_ServeLiveOnly"}, note: "Pesapal (9.7b-2): live only"},
		"dpo.go":        {kind: split, refusals: []string{"cards_test.go:TestCardAdapters_ServeLiveOnly"}, note: "DPO (9.7b-2): live only"},
		"topuplimit.go": {kind: internal, note: "Redis: live API top-ups' rolling-hour count (8.2c-2)"},
		"daraja.go":     {kind: split, refusals: []string{"simulator_test.go:TestDaraja_RefusesSandboxPushes"}},
		"simulator.go":  {kind: split, refusals: []string{"simulator_test.go:TestSTKSimulator_Refusals"}, note: "the STK simulator (task 8.2c)"},
	},
	"webhooks": {
		"accounts.go":   {kind: internal},
		"identity.go":   {kind: internal},
		"clickhouse.go": {kind: internal},
		"sender.go":     {kind: eventDriven, note: "the client's own URL; events reach only endpoints of their environment from 8.2d"},
	},
}

// clientOperations is every operation a spec lets an API client call
// (security clientToken), by spec file. Each one is reached by both
// sandbox and live credentials, so its service's adapters must all be
// internal or split.
var clientOperations = map[string][]string{
	"payments.yaml": {"createCheckoutLink", "createTopup", "getTopup"},
	"applications.yaml": { // tasks 10.2 and 10.4
		"chooseApplicationOption", "createApplication", "getApplication", "getApplicationForm", "listApplications",
		"requestMoreApplicationOptions", "submitApplication", "updateApplication", "withdrawApplication",
	},
	"messaging.yaml": {
		"cancelCampaign", "confirmRecipientUpload", "createCampaign", "createRecipientUpload",
		"getCampaign", "getMessage", "getMessageTimeline", "getRecipientUpload",
		"listCampaigns", "listMessages", "sendMessage", "sendMessageBatch",
	},
}

func TestSandboxIsolation_EveryAdapterIsAccountedFor(t *testing.T) {
	dirs, err := filepath.Glob("../../internal/*/adapters")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		svc := filepath.Base(filepath.Dir(dir))
		seen[svc] = true
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		on := map[string]bool{}
		for _, f := range files {
			name := filepath.Base(f)
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			on[name] = true
			row, ok := adapters[svc][name]
			if !ok {
				t.Errorf("internal/%s/adapters/%s isn't accounted for: say how it keeps sandbox and live apart", svc, name)
				continue
			}
			if row.kind == split && len(row.refusals) == 0 {
				t.Errorf("%s/%s is split but names no refusal test", svc, name)
			}
			for _, ref := range row.refusals {
				file, test, _ := strings.Cut(ref, ":")
				if !hasTest(t, filepath.Join(dir, file), test) {
					t.Errorf("%s/%s names %s, which doesn't exist", svc, name, ref)
				}
			}
		}
		for name := range adapters[svc] {
			if !on[name] {
				t.Errorf("internal/%s/adapters/%s is listed but no longer exists", svc, name)
			}
		}
	}
	for svc := range adapters {
		if !seen[svc] {
			t.Errorf("%s is listed but has no adapters directory", svc)
		}
	}
}

func TestSandboxIsolation_ClientOperationsReachOnlySplitAdapters(t *testing.T) {
	specs, err := filepath.Glob("../../docs/api/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, path := range specs {
		if strings.HasSuffix(path, ".oapi-codegen.yaml") {
			continue
		}
		name := filepath.Base(path)
		ops := clientTokenOperations(t, path)
		slices.Sort(ops)
		want := slices.Clone(clientOperations[name])
		slices.Sort(want)
		if !slices.Equal(ops, want) {
			t.Errorf("%s: operations open to API clients are %v; the isolation table lists %v", name, ops, want)
		}
		if len(ops) == 0 {
			continue
		}
		found++
		svc := strings.TrimSuffix(name, ".yaml")
		rows, ok := adapters[svc]
		if !ok {
			t.Errorf("%s opens operations to API clients but its service has no row", name)
		}
		for file, row := range rows {
			if row.kind != internal && row.kind != split {
				t.Errorf("%s opens operations to API clients, so %s/%s must be split (a fake for sandbox), not %s", name, svc, file, row.kind)
			}
		}
	}
	if found == 0 {
		t.Fatal("no operation is open to API clients; the spec walk found nothing")
	}
}

// clientTokenOperations are the operations of one spec whose security
// (their own, or the spec's default) allows clientToken.
func clientTokenOperations(t *testing.T, path string) []string {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var out []string
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			sec := doc.Security
			if op.Security != nil {
				sec = *op.Security
			}
			for _, req := range sec {
				if _, ok := req["clientToken"]; ok {
					out = append(out, op.OperationID)
					break
				}
			}
		}
	}
	return out
}

func hasTest(t *testing.T, path, name string) bool {
	t.Helper()
	src, err := os.ReadFile(path) //nolint:gosec // a file of this repository named by the table above
	if err != nil {
		return false
	}
	return regexp.MustCompile(`(?m)^func ` + regexp.QuoteMeta(name) + `\(t \*testing\.T\)`).Match(src)
}

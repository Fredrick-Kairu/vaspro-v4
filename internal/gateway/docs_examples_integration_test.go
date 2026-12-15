//go:build integration

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/pquerna/otp"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/clamd"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/daraja"
)

// TestGateway_DocsExamples_RunInTheSandbox is task 8.1's "the docs are
// tests" (OQ-39): every operation in the public reference
// (docs/portal/openapi.public_gen.yaml) runs its own example through the
// gateway against real services, a throwaway stack this test starts and
// removes, and its answer must be one the spec documents, matching its
// schema. API-client operations run with a sandbox client's token, so
// they reach only simulators. The quickstart guide runs too: the SMS it
// sends to a reserved number comes back as a message.delivered webhook,
// verified by the Go snippet. The test fails if a public operation has
// no step.
//
// An example is sent as written, except where it names something that
// must exist (an account, a client, an endpoint, an upload) or a URL or
// environment the test controls: each step says what it overrides.
func TestGateway_DocsExamples_RunInTheSandbox(t *testing.T) {
	root := repoRoot(t)
	smtp := startFakeSMTPServer(t)
	rail := daraja.New(gateDaraja)
	t.Cleanup(rail.Close)
	scanner, err := clamd.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scanner.Close)
	store := testkit.StartObjectStorage(t)
	natsURL := testkit.StartNATSURL(t)
	packsDir := filepath.Join(root, "packs")
	dsn := func(schema string) string {
		pg := testkit.StartPostgres(t, testkit.WithMigrations(filepath.Join(root, "migrations", schema)))
		return pg.DSN() + "&search_path=" + schema + ",public"
	}
	identityGRPC, accountsGRPC, ledgerGRPC, contactsGRPC := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)
	webhooksGRPC := freeTCPAddr(t)
	accountsHTTP, ledgerHTTP, paymentsHTTP, webhooksHTTP := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)
	contactsHTTP, messagingHTTP, applicationsHTTP, ussdHTTP := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)

	startService(t, "accounts", accountsHTTP,
		"ACCOUNTS_DATABASE_URL="+dsn("accounts"), "ACCOUNTS_NATS_URL="+natsURL, "ACCOUNTS_HTTP_ADDR="+accountsHTTP,
		"ACCOUNTS_GRPC_ADDR="+accountsGRPC, "ACCOUNTS_PACKS_DIR="+packsDir, "ACCOUNTS_IDENTITY_GRPC_ADDR="+identityGRPC, "ACCOUNTS_LEDGER_GRPC_ADDR="+ledgerGRPC, "ACCOUNTS_WEBHOOKS_GRPC_ADDR="+webhooksGRPC)
	identityURL := startRealIdentityWithLogs(t, smtp.Addr(), nil,
		"IDENTITY_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "IDENTITY_GRPC_ADDR="+identityGRPC)
	startService(t, "ledger", ledgerHTTP,
		"LEDGER_DATABASE_URL="+dsn("ledger"), "LEDGER_NATS_URL="+natsURL, "LEDGER_HTTP_ADDR="+ledgerHTTP,
		"LEDGER_GRPC_ADDR="+ledgerGRPC, "LEDGER_IDENTITY_GRPC_ADDR="+identityGRPC, "LEDGER_ACCOUNTS_GRPC_ADDR="+accountsGRPC,
		"LEDGER_PACKS_DIR="+packsDir, "LEDGER_DEV_TOPUPS=true")
	startService(t, "contacts", contactsHTTP,
		"CONTACTS_DATABASE_URL="+dsn("contacts"), "CONTACTS_NATS_URL="+natsURL, "CONTACTS_HTTP_ADDR="+contactsHTTP,
		"CONTACTS_GRPC_ADDR="+contactsGRPC, "CONTACTS_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "CONTACTS_PACKS_DIR="+packsDir,
		"CONTACTS_OBJECT_STORAGE_ENDPOINT="+store.Endpoint, "CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT="+store.Endpoint,
		"CONTACTS_OBJECT_STORAGE_ACCESS_KEY="+store.AccessKey, "CONTACTS_OBJECT_STORAGE_SECRET_KEY="+store.SecretKey,
		"CONTACTS_OBJECT_STORAGE_REGION=us-east-1", "CONTACTS_CLAMAV_ADDR="+scanner.Addr(),
		"CONTACTS_FILES_KMS_KEY="+randomBase64Key(t), "CONTACTS_DOWNLOAD_KEY="+randomBase64Key(t),
		"CONTACTS_DOWNLOAD_BASE_URL=https://api.example.test")

	gwLogs := &syncBuffer{}
	r := newGateGateway(t, gateBackends{
		identity: identityURL, accounts: "http://" + accountsHTTP, ledger: "http://" + ledgerHTTP,
		payments: "http://" + paymentsHTTP, webhooks: "http://" + webhooksHTTP,
		contacts: "http://" + contactsHTTP, messaging: "http://" + messagingHTTP,
		applications: "http://" + applicationsHTTP, ussd: "http://" + ussdHTTP,
	}, slog.New(slog.NewJSONHandler(gwLogs, nil)))
	gw := httptest.NewServer(r)
	t.Cleanup(gw.Close)

	paymentsDSN, paymentsKMS := dsn("payments"), randomBase64Key(t)
	startService(t, "payments", paymentsHTTP,
		"PAYMENTS_DATABASE_URL="+paymentsDSN, "PAYMENTS_NATS_URL="+natsURL, "PAYMENTS_HTTP_ADDR="+paymentsHTTP,
		"PAYMENTS_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "PAYMENTS_IDENTITY_GRPC_ADDR="+identityGRPC,
		"PAYMENTS_LEDGER_GRPC_ADDR="+ledgerGRPC, "PAYMENTS_PACKS_DIR="+packsDir, "PAYMENTS_REDIS_URL="+testkit.StartRedisURL(t),
		"DARAJA_BASE_URL="+rail.URL(), "PAYMENTS_CREDENTIALS_KMS_KEY="+paymentsKMS,
		"PAYMENTS_CALLBACK_BASE_URL="+gw.URL, "PAYMENTS_CALLBACK_SECRET="+randomBase64Key(t),
		"PAYMENTS_DARAJA_CALLBACK_CIDRS=127.0.0.1/32", "PAYMENTS_CHECKOUT_SECRET="+randomBase64Key(t),
		"PAYMENTS_SWEEP_INTERVAL=500ms")
	startService(t, "webhooks", webhooksHTTP,
		"WEBHOOKS_DATABASE_URL="+dsn("webhooks"), "WEBHOOKS_NATS_URL="+natsURL, "WEBHOOKS_HTTP_ADDR="+webhooksHTTP, "WEBHOOKS_GRPC_ADDR="+webhooksGRPC,
		"WEBHOOKS_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "WEBHOOKS_IDENTITY_GRPC_ADDR="+identityGRPC,
		"WEBHOOKS_SECRETS_KMS_KEY="+randomBase64Key(t), "WEBHOOKS_SECRET_FINGERPRINT_KEY="+randomBase64Key(t),
		"WEBHOOKS_ALLOW_INSECURE_URLS=true", "WEBHOOKS_PACKS_DIR="+packsDir,
		"WEBHOOKS_CLICKHOUSE_URL="+testkit.StartClickHouse(t, testkit.WithClickHouseMigrations(filepath.Join(root, "migrations/clickhouse"))),
		"WEBHOOKS_RETRY_SCHEDULE=1s,1s", "WEBHOOKS_POLL_INTERVAL=200ms", "WEBHOOKS_STREAM_RETRY=200ms", "WEBHOOKS_SINK_WAIT=200ms")
	startService(t, "messaging", messagingHTTP,
		"MESSAGING_DATABASE_URL="+dsn("messaging"), "MESSAGING_HTTP_ADDR="+messagingHTTP, "MESSAGING_REDIS_URL="+testkit.StartRedisURL(t),
		"MESSAGING_NATS_URL="+natsURL, "MESSAGING_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "MESSAGING_CONTACTS_GRPC_ADDR="+contactsGRPC,
		"MESSAGING_LEDGER_GRPC_ADDR="+ledgerGRPC, "MESSAGING_IDENTITY_GRPC_ADDR="+identityGRPC, "MESSAGING_PACKS_DIR="+packsDir,
		"MESSAGING_RECIPIENT_HASH_KEY="+randomBase64Key(t),
		"MESSAGING_ENGINE_AMQP_URL=amqp://guest:guest@127.0.0.1:1/", // no engine: the sandbox never needs one
		"MESSAGING_PUBLIC_BASE_URL=https://api.example.test", "MESSAGING_DLR_TOKEN_KEY="+randomBase64Key(t),
		"MESSAGING_SANDBOX_POLL=200ms", "MESSAGING_CAMPAIGN_POLL=200ms", "MESSAGING_SETTLE_INTERVAL=1s",
		"MESSAGING_OBJECT_STORAGE_ENDPOINT="+store.Endpoint, "MESSAGING_OBJECT_STORAGE_PUBLIC_ENDPOINT="+store.Endpoint,
		"MESSAGING_OBJECT_STORAGE_ACCESS_KEY="+store.AccessKey, "MESSAGING_OBJECT_STORAGE_SECRET_KEY="+store.SecretKey,
		"MESSAGING_OBJECT_STORAGE_REGION=us-east-1", "MESSAGING_CLAMAV_ADDR="+scanner.Addr(), "MESSAGING_FILES_KMS_KEY="+randomBase64Key(t))

	startService(t, "applications", applicationsHTTP,
		"APPLICATIONS_DATABASE_URL="+dsn("applications"), "APPLICATIONS_NATS_URL="+natsURL, "APPLICATIONS_HTTP_ADDR="+applicationsHTTP,
		"APPLICATIONS_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "APPLICATIONS_IDENTITY_GRPC_ADDR="+identityGRPC, "APPLICATIONS_PACKS_DIR="+packsDir,
		// Billing isn't in this stack: the sandbox never reaches it, and the address is dialled lazily.
		"APPLICATIONS_BILLING_GRPC_ADDR=127.0.0.1:1",
		"APPLICATIONS_SANDBOX_DELAY=200ms", "APPLICATIONS_SANDBOX_INTERVAL=100ms",
		// The sandbox never emails; the settings are required all the same.
		"APPLICATIONS_SMTP_ADDR="+smtp.Addr(), "APPLICATIONS_EMAIL_FROM=no-reply@vaspro.example",
		"APPLICATIONS_DASHBOARD_URL=https://dashboard.example.test")
	startService(t, "ussd", ussdHTTP,
		"USSD_DATABASE_URL="+dsn("ussd"), "USSD_NATS_URL="+natsURL, "USSD_HTTP_ADDR="+ussdHTTP,
		"USSD_REDIS_URL="+testkit.StartRedisURL(t), "USSD_ACCOUNTS_GRPC_ADDR="+accountsGRPC, "USSD_PACKS_DIR="+packsDir,
		"USSD_NUMBER_HASH_KEY="+randomBase64Key(t), "USSD_SECRETS_KMS_KEY="+randomBase64Key(t),
		"USSD_GATEWAY_VASPRO_SECRETS="+randomBase64Key(t),
		// Billing isn't in this stack: the sandbox never asks it, and the address is dialled lazily.
		"USSD_BILLING_GRPC_ADDR=127.0.0.1:1", "USSD_LEDGER_GRPC_ADDR="+ledgerGRPC)

	// --- the developer signs up and creates a Kenyan account ---
	_, session := signUpVerifySetPasswordAndSignIn(t, r, smtp, "dev@example.com")
	status, account := gwDoJSON(t, r, http.MethodPost, "/v1/accounts/tenants", session,
		map[string]string{"display_name": "Duka Bora", "country_code": "KE"}, "create-account")
	if status != http.StatusCreated {
		t.Fatalf("create account: %d %v", status, account)
	}
	tenant := account["id"].(string)

	// --- what VASPRO's staff set up: a KES list price (maker and
	// checker), the account's live money, and VASPRO's paybill ---
	_, staff1 := signUpVerifySetPasswordAndSignIn(t, r, smtp, "ops1@example.com")
	_, staff2 := signUpVerifySetPasswordAndSignIn(t, r, smtp, "ops2@example.com")
	runVasproCLI(t, identityURL, "identity", "grant-staff", "-by", "docs-operator", "ops1@example.com")
	runVasproCLI(t, identityURL, "identity", "grant-staff", "-by", "docs-operator", "ops2@example.com")
	status, price := gwDoJSON(t, r, http.MethodPost, "/v1/ledger/staff/token-prices", staff1,
		map[string]any{"service_code": "sms", "currency": "KES", "minor_per_token": "80", "effective_from": "2026-01-01T00:00:00Z"}, "list-price")
	if status != http.StatusCreated {
		t.Fatalf("list price: %d %v", status, price)
	}
	stepUp(t, r, smtp, staff2)
	if status, got := gwDoJSON(t, r, http.MethodPost, "/v1/ledger/staff/token-prices/"+price["id"].(string)+"/approval", staff2, nil, "approve-price"); status != http.StatusOK {
		t.Fatalf("approving the price: %d %v", status, got)
	}
	if status, got := gwDoJSON(t, r, http.MethodPost, "/v1/ledger/staff/dev-top-ups", staff1,
		map[string]any{"tenant_id": tenant, "currency": "KES", "amount_minor": 1300000}, "dev-top-up"); status != http.StatusCreated {
		t.Fatalf("dev top-up: %d %v", status, got)
	}
	setUpPaybill(t, root, paymentsDSN, paymentsKMS, identityGRPC, rail.URL())

	run := newDocsRun(t, gw.URL, root)
	run.session = session
	p := map[string]string{"tenantId": tenant, "id": tenant}

	// --- the session's account, and step-up ---
	run.step("selectSessionTenant", authSession, p, nil, set("tenant_id", tenant))
	run.step("listMyMemberships", authSession, p, nil, nil)
	run.step("getTenant", authSession, p, nil, nil)
	run.step("listServices", authSession, p, nil, nil)
	run.step("listKycChecks", authSession, p, nil, nil)
	since := smtp.count()
	run.step("createStepUpEmail", authSession, p, nil, nil)
	run.step("createStepUpEmailConfirmation", authSession, p, nil, set("code", extractCode(t, smtp.waitForNext(t, since))))
	codes := enrolTOTP(t, r, session)
	run.step("createStepUpTotpVerification", authSession, p, nil, set("code", codes.next(t)))

	// --- API clients: a sandbox client for everything an API key calls ---
	scopes := []any{"sms:send", "sms:read", "payments:topup", "payments:checkout", "applications:read", "applications:manage", "ussd:read", "ussd:manage", "billing:read"}
	client := run.step("createApiClient", authSession, p, nil, func(b map[string]any) {
		b["name"], b["environment"], b["scopes"], b["ip_allowlist"] = "Docs examples", "sandbox", scopes, []any{}
	})
	clientID := client["id"].(string)
	clientSecret := client["secret"].(map[string]any)["secret"].(string)

	// --- the go-live checklist (task 8.5), worked out through the real
	// ledger and webhooks: the staff dev top-up counts here (dev top-ups
	// are on), the account is still in the sandbox and has no live
	// endpoint, so a live client is AUTH-4027 ---
	golive := run.step("getGoLiveChecklist", authSession, p, nil, nil)
	missing := []string{}
	for _, it := range golive["items"].([]any) {
		if item := it.(map[string]any); item["done"] != true {
			missing = append(missing, item["key"].(string))
		}
	}
	if golive["complete"] != false || strings.Join(missing, ",") != "kyc_tier,callback_url" {
		t.Fatalf("the go-live checklist: %v", golive)
	}
	if status, got := gwDoJSON(t, r, http.MethodPost, "/v1/auth/api-clients", session,
		map[string]any{"name": "too soon", "environment": "live", "scopes": []string{"sms:send"}}, "live-too-soon"); status != http.StatusForbidden ||
		got["code"] != "AUTH-4027" || !strings.Contains(got["detail"].(string), "callback_url") {
		t.Fatalf("a live client before going live: %d %v", status, got)
	}
	p["id"] = clientID
	run.step("listApiClients", authSession, p, nil, nil)
	run.step("getApiClient", authSession, p, nil, nil)
	extra := run.step("createApiClientSecret", authSession, p, nil, nil)
	p["secretId"] = extra["id"].(string)
	run.step("revokeApiClientSecret", authSession, p, nil, nil)
	tok := run.step("createOAuthToken", authNone, p, nil, func(b map[string]any) {
		b["client_id"], b["client_secret"], b["scope"] = clientID, clientSecret, "sms:send sms:read payments:topup payments:checkout applications:read applications:manage ussd:read ussd:manage billing:read"
	})
	run.token = tok["access_token"].(string)
	explorer := run.step("createExplorerToken", authSession, p, nil, func(b map[string]any) { b["client_id"] = clientID })

	// --- webhooks: a sandbox endpoint, served by the Go snippet's
	// receiver, which verifies every delivery ---
	receiverAddr := freeTCPAddr(t)
	ep := run.step("createWebhookEndpoint", authSession, p, nil, func(b map[string]any) {
		b["url"], b["environment"], b["events"] = "http://"+receiverAddr+"/hook", "sandbox", []any{"*"}
	})
	p["endpointId"] = ep["id"].(string)
	startSnippetReceiver(t, root, receiverAddr, ep["secret"].(string))
	run.step("verifyWebhookEndpoint", authSession, p, nil, nil)
	run.step("listWebhookEndpoints", authSession, p, nil, nil)
	run.step("getWebhookEndpoint", authSession, p, nil, nil)
	run.step("updateWebhookEndpoint", authSession, p, nil, nil)
	test := run.step("sendWebhookTestEvent", authSession, p, nil, nil)
	p["deliveryId"] = test["id"].(string)
	eventually(t, "the test event's delivery", 20*time.Second, func() bool {
		for _, v := range readReceiver(t, receiverAddr).Verified {
			if v.Type == "webhook.test" {
				return true
			}
		}
		return false
	})
	run.step("listWebhookDeliveries", authSession, p, nil, nil)
	run.step("getWebhookDelivery", authSession, p, nil, nil)
	run.step("replayWebhookDelivery", authSession, p, nil, nil)

	// --- the quickstart: an SMS to a reserved number, and its delivery
	// report as a verified webhook ---
	msg := run.step("sendMessage", authClient, p, nil, nil)
	p["messageId"] = msg["id"].(string)
	eventually(t, "message.delivered at the endpoint (the quickstart)", 60*time.Second, func() bool {
		for _, v := range readReceiver(t, receiverAddr).Verified {
			if v.Type == "message.delivered" {
				return true
			}
		}
		return false
	})
	if got := readReceiver(t, receiverAddr); got.Rejected != 0 {
		t.Fatalf("the snippet refused %d deliveries", got.Rejected)
	}
	// The explorer's token sends as the sandbox client, and the message
	// says who sent it (task 8.3).
	clientToken := run.token
	run.token = explorer["access_token"].(string)
	status, fromExplorer, _ := run.call("sendMessage", authClient, p, nil, nil)
	run.token = clientToken
	if status != http.StatusAccepted || fromExplorer["explorer_user_id"] == nil || fromExplorer["environment"] != "sandbox" {
		t.Fatalf("a send from the explorer: %d %v", status, fromExplorer)
	}
	run.step("getMessage", authClient, p, nil, nil)
	run.step("getMessageTimeline", authClient, p, nil, nil)
	run.step("listMessages", authClient, p, nil, nil)
	run.step("sendMessageBatch", authClient, p, nil, nil)

	// --- sandbox top-ups and links ---
	top := run.step("createTopup", authClient, p, nil, nil)
	p["topupId"] = top["id"].(string)
	run.step("getTopup", authClient, p, nil, nil)
	run.step("createCheckoutLink", authClient, p, nil, nil)

	// --- campaigns, from an uploaded file of reserved numbers ---
	ticket := run.step("createRecipientUpload", authClient, p, nil, nil)
	p["uploadId"] = ticket["upload"].(map[string]any)["id"].(string)
	postUpload(t, ticket, "phone\n+254700000003\n+254700000004\n")
	run.step("confirmRecipientUpload", authClient, p, nil, nil)
	eventually(t, "the upload to be scanned", 30*time.Second, func() bool {
		_, got, _ := run.call("getRecipientUpload", authClient, p, nil, nil)
		return got["status"] == "ready"
	})
	run.step("getRecipientUpload", authClient, p, nil, nil)
	camp := run.step("createCampaign", authClient, p, nil, func(b map[string]any) {
		b["audience"] = map[string]any{"type": "upload", "id": p["uploadId"]}
		b["scheduled_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339) // so it can be cancelled below
	})
	p["campaignId"] = camp["id"].(string)
	run.step("getCampaign", authClient, p, nil, nil)
	run.step("listCampaigns", authClient, p, nil, nil)
	run.step("cancelCampaign", authClient, p, nil, nil)

	// --- a sandbox sender ID application (task 10.2): a sandbox
	// client's needs neither the tier nor its documents, so each step
	// runs its own example ---
	p["kind"] = "sender_id"
	run.step("getApplicationForm", authClient, p, nil, nil)
	appl := run.step("createApplication", authClient, p, nil, nil)
	if appl["environment"] != "sandbox" {
		t.Fatalf("a sandbox client's application is %v", appl["environment"])
	}
	p["applicationId"] = appl["id"].(string)
	run.step("listApplications", authClient, p, nil, nil)
	run.step("updateApplication", authClient, p, nil, nil)
	submitted := run.step("submitApplication", authClient, p, nil, nil)
	if ref, _ := submitted["reference"].(string); !strings.HasPrefix(ref, "APP-") {
		t.Fatalf("submitted with no reference: %v", submitted)
	}
	run.step("getApplication", authClient, p, nil, nil)
	run.step("withdrawApplication", authClient, p, nil, nil)

	// --- a sandbox USSD menu app (task 11.4): created, changed, its
	// secret replaced, a menu drafted and published twice, then rolled
	// back to the first ---
	ussdApp := run.step("createUssdApp", authClient, p, nil, nil)
	if a := ussdApp["app"].(map[string]any); a["environment"] != "sandbox" || ussdApp["secret"] == nil {
		t.Fatalf("a sandbox client's USSD app: %v", ussdApp)
	} else {
		p["appId"] = a["id"].(string)
	}
	run.step("listUssdApps", authClient, p, nil, nil)
	run.step("getUssdApp", authClient, p, nil, nil)
	run.step("updateUssdApp", authClient, p, nil, nil)
	run.step("rotateUssdAppSecret", authClient, p, nil, nil)
	run.step("saveUssdMenuDraft", authClient, p, nil, nil)
	run.step("publishUssdMenuDraft", authClient, p, nil, nil)
	if status, got, _ := run.call("saveUssdMenuDraft", authClient, p, nil, nil); status != http.StatusOK {
		t.Fatalf("a second draft: %d %v", status, got)
	}
	if status, got, _ := run.call("publishUssdMenuDraft", authClient, p, nil, nil); status != http.StatusOK || got["number"] != float64(2) {
		t.Fatalf("version 2: %d %v", status, got)
	}
	run.step("listUssdMenuVersions", authClient, p, nil, nil)
	p["number"] = "1"
	run.step("getUssdMenuVersion", authClient, p, nil, nil)
	if back := run.step("rollBackUssdMenu", authClient, p, nil, nil); back["current_version"] != float64(1) {
		t.Fatalf("rolled back to %v", back["current_version"])
	}
	// --- the handset simulator (task 11.8): the sandbox client walks its
	// menu through the API alone, then cancels a second session ---
	sim := run.step("startUssdSimulation", authClient, p, nil, func(b map[string]any) {
		delete(b, "code")
		b["app_id"] = p["appId"]
	})
	if sim["version"] != "published v1" || sim["preview"] != false || sim["continue"] != true {
		t.Fatalf("the simulator's first screen: %v", sim)
	}
	p["simulationId"] = sim["session_id"].(string)
	run.step("sendUssdSimulationInput", authClient, p, nil, nil)
	if status, again, _ := run.call("startUssdSimulation", authClient, p, nil, func(b map[string]any) {
		delete(b, "code")
		b["app_id"] = p["appId"]
	}); status != http.StatusCreated {
		t.Fatalf("a second simulation: %d %v", status, again)
	} else {
		p["simulationId"] = again["session_id"].(string)
	}
	if ended := run.step("cancelUssdSimulation", authClient, p, nil, nil); ended["ended_reason"] != "user_cancel" {
		t.Fatalf("cancelled: %v", ended)
	}

	// --- a sandbox channel on the sandbox's shared code (task 11.6):
	// listed free, claimed, pointed at the app, released ---
	p["parent"] = "999"
	run.step("listFreeUssdCodes", authClient, p, url.Values{"kind": {"ussd_shared_channel"}, "limit": {"2"}}, nil)
	ussdCode := run.step("claimUssdCode", authClient, p, nil, nil)
	if ussdCode["environment"] != "sandbox" || ussdCode["code"] != "*999*12#" {
		t.Fatalf("a sandbox client's channel: %v", ussdCode)
	}
	p["codeId"] = ussdCode["id"].(string)
	run.step("listUssdCodes", authClient, p, nil, nil)
	run.step("getUssdCode", authClient, p, nil, nil)
	run.step("setUssdCodeApp", authClient, p, nil, func(b map[string]any) { b["app_id"] = p["appId"] })
	if released := run.step("releaseUssdCode", authClient, p, nil, nil); released["status"] != "released" {
		t.Fatalf("released: %v", released)
	}
	// --- the USSD setup's status (task 11.7): the sandbox's USSD wallet,
	// never charged, through the real ledger ---
	if st := run.step("getUssdStatus", authClient, p, nil, nil); st["alert"] != "none" || st["auto_buy"] != false || st["low_balance_level"] != nil {
		t.Fatalf("a sandbox client's USSD status: %v", st)
	}

	// A sandbox shortcode: the sandbox finds its options on its own; the
	// client asks for more, then chooses one (task 10.4). The choice names
	// an option that must exist, so its ID is overridden.
	status, code, _ := run.call("createApplication", authClient, p, nil, func(b map[string]any) {
		b["kind"], b["networks"], b["preference"] = "shortcode", []any{"SAFARICOM"}, "Something short"
		delete(b, "name")
	})
	if status != http.StatusCreated {
		t.Fatalf("a sandbox shortcode: %d %v", status, code)
	}
	p["applicationId"], p["network"] = code["id"].(string), "SAFARICOM"
	if status, got, _ := run.call("submitApplication", authClient, p, nil, nil); status != http.StatusOK {
		t.Fatalf("submitting the shortcode: %d %v", status, got)
	}
	choosing := func() map[string]any {
		var opt map[string]any
		eventually(t, "the sandbox to offer options", 20*time.Second, func() bool {
			_, got, _ := run.call("getApplication", authClient, p, nil, nil)
			it := got["items"].([]any)[0].(map[string]any)
			if it["state"] != "client_choosing" {
				return false
			}
			opt = it["options"].([]any)[0].(map[string]any)
			return true
		})
		return opt
	}
	choosing()
	run.step("requestMoreApplicationOptions", authClient, p, nil, nil)
	opt := choosing()
	run.step("chooseApplicationOption", authClient, p, nil, func(b map[string]any) { b["option_id"] = opt["id"] })

	// The dashboard's notifications of those moves (task 10.6); marking
	// one read names one that must exist, so its ID is overridden.
	notes := run.step("listApplicationNotifications", authSession, p, nil, nil)
	if list, _ := notes["notifications"].([]any); len(list) == 0 {
		t.Fatalf("no notifications: %v", notes)
	} else {
		p["notificationId"] = list[0].(map[string]any)["id"].(string)
	}
	run.step("markApplicationNotificationRead", authSession, p, nil, nil)

	// --- wallets and tokens (the live KES wallet staff topped up) ---
	run.step("listTenantTokenPrices", authSession, p, nil, nil)
	run.step("quoteTokenPurchase", authSession, p, url.Values{"service_code": {"sms"}, "currency": {"KES"}, "tokens": {"10000"}}, nil)
	run.step("createTokenPurchase", authSession, p, nil, nil)
	run.step("listTenantAutoBuyRules", authSession, p, nil, nil)
	rule := maps.Clone(p)
	rule["serviceCode"], rule["currency"] = "sms", "KES"
	run.step("setTenantAutoBuyRule", authSession, rule, nil, nil)
	bal := run.step("listBalances", authSession, p, nil, nil)
	for _, b := range bal["balances"].([]any) {
		if b := b.(map[string]any); b["type"] == "main_wallet" && b["currency"] == "KES" {
			p["accountId"] = b["account_id"].(string)
		}
	}
	run.step("getStatement", authSession, p, nil, nil)
	// The wallets through the sandbox client's own token (task 11.7): its
	// environment's only, each service wallet with its alert.
	status, clientBals, _ := run.call("listBalances", authClient, p, nil, nil)
	if status != http.StatusOK || len(clientBals["balances"].([]any)) == 0 {
		t.Fatalf("a client's balances: %d %v", status, clientBals)
	}
	for _, b := range clientBals["balances"].([]any) {
		if b := b.(map[string]any); b["currency"] != "XTS" || (b["type"] == "service_wallet" && b["alert"] == nil) {
			t.Fatalf("a sandbox client sees %v", b)
		}
	}

	// --- top-up details and the payer allowlist ---
	stepUp(t, r, smtp, session)
	run.step("getTopupDetails", authSession, p, nil, nil)
	payer := run.step("addPayer", authSession, p, nil, nil)
	p["payerId"] = payer["id"].(string)
	run.step("listPayers", authSession, p, nil, nil)
	run.step("removePayer", authSession, p, nil, nil)

	// --- the account's own limits ---
	run.step("listLimits", authSession, p, nil, nil)
	limit := run.step("setLimit", authSession, p, nil, nil)
	p["limitId"] = limit["id"].(string)
	run.step("deleteLimit", authSession, p, nil, nil)

	// --- reports, notices, and retiring things ---
	today := time.Now().UTC().Format(time.DateOnly)
	run.step("getDailyActivity", authSession, p, url.Values{"from": {today}, "to": {today}}, nil)
	run.step("listNotices", authSession, p, nil, nil)
	run.step("rotateWebhookEndpointSecret", authSession, p, nil, nil)
	second := run.call2(t, "createWebhookEndpoint", p, func(b map[string]any) {
		b["url"], b["environment"], b["events"] = "http://"+receiverAddr+"/hook", "live", []any{"*"}
	})
	p["endpointId"] = second
	run.step("disableWebhookEndpoint", authSession, p, nil, nil)
	run.step("deleteWebhookEndpoint", authSession, p, nil, nil)
	other := run.call2(t, "createApiClient", p, func(b map[string]any) {
		b["name"], b["environment"], b["scopes"], b["ip_allowlist"] = "To revoke", "sandbox", []any{"sms:read"}, []any{}
	})
	p["id"] = other
	run.step("revokeApiClient", authSession, p, nil, nil)

	run.requireEveryOperation(t)
	if strings.Contains(gwLogs.String(), clientSecret) || strings.Contains(gwLogs.String(), run.token) {
		t.Fatal("a secret or token is in the gateway's log")
	}
}

type authKind int

const (
	authNone authKind = iota
	authSession
	authClient
)

// set overrides one field of an example body.
func set(key string, v any) func(map[string]any) {
	return func(b map[string]any) { b[key] = v }
}

// docsRun sends the public spec's examples and checks the answers.
type docsRun struct {
	t       *testing.T
	base    string
	spec    *openapi3.T
	router  routers.Router
	ops     map[string]docsOp
	done    map[string]bool
	session string
	token   string
	keys    int
}

type docsOp struct {
	method, path string
	op           *openapi3.Operation
}

func newDocsRun(t *testing.T, base, root string) *docsRun {
	t.Helper()
	loader := openapi3.NewLoader()
	spec, err := loader.LoadFromFile(filepath.Join(root, "docs/portal/openapi.public_gen.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec.Servers = openapi3.Servers{{URL: base}}
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]docsOp{}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			ops[op.OperationID] = docsOp{method: method, path: path, op: op}
		}
	}
	return &docsRun{t: t, base: base, spec: spec, router: router, ops: ops, done: map[string]bool{}}
}

var pathParam = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// call sends an operation's example (changed by override) and answers
// its status, its JSON body and its headers.
func (d *docsRun) call(opID string, auth authKind, params map[string]string, query url.Values, override func(map[string]any)) (int, map[string]any, http.Header) {
	t := d.t
	t.Helper()
	o, ok := d.ops[opID]
	if !ok {
		t.Fatalf("%s isn't in the public spec", opID)
	}
	path := pathParam.ReplaceAllStringFunc(o.path, func(m string) string {
		v, ok := params[m[1:len(m)-1]]
		if !ok {
			t.Fatalf("%s: no value for %s", opID, m)
		}
		return url.PathEscape(v)
	})
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var body io.Reader
	contentType := ""
	if o.op.RequestBody != nil {
		for ct, mt := range o.op.RequestBody.Value.Content {
			ex := map[string]any{}
			if m, ok := mt.Example.(map[string]any); ok {
				maps.Copy(ex, m)
			}
			if override != nil {
				override(ex)
			}
			contentType = ct
			if ct == "application/x-www-form-urlencoded" {
				f := url.Values{}
				for k, v := range ex {
					f.Set(k, fmt.Sprint(v))
				}
				body = strings.NewReader(f.Encode())
			} else {
				b, _ := json.Marshal(ex)
				body = bytes.NewReader(b)
			}
		}
	}
	req, err := http.NewRequest(strings.ToUpper(o.method), d.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	switch auth {
	case authSession:
		req.Header.Set("Authorization", "Bearer "+d.session)
	case authClient:
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	if o.method != http.MethodGet && o.path != tokenPath {
		d.keys++
		req.Header.Set("Idempotency-Key", opID+"-"+strconv.Itoa(d.keys))
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own gateway
	if err != nil {
		t.Fatalf("%s: %v", opID, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var got map[string]any
	_ = json.Unmarshal(raw, &got)

	// The answer is one the spec documents, matching its schema.
	vreq := req.Clone(context.Background())
	vreq.Body = nil
	route, pathParams, err := d.router.FindRoute(vreq)
	if err != nil {
		t.Fatalf("%s: the public spec has no route for %s %s: %v", opID, req.Method, path, err)
	}
	in := &openapi3filter.RequestValidationInput{Request: vreq, PathParams: pathParams, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}}
	if err := openapi3filter.ValidateResponse(context.Background(), &openapi3filter.ResponseValidationInput{
		RequestValidationInput: in, Status: resp.StatusCode, Header: resp.Header, Body: io.NopCloser(bytes.NewReader(raw)),
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}); err != nil {
		t.Errorf("%s answered %d, which doesn't match the spec: %v\n%s", opID, resp.StatusCode, err, raw)
	}
	return resp.StatusCode, got, resp.Header
}

const tokenPath = "/v1/oauth/token"

// step runs an operation's example and requires a success.
func (d *docsRun) step(opID string, auth authKind, params map[string]string, query url.Values, override func(map[string]any)) map[string]any {
	d.t.Helper()
	status, got, _ := d.call(opID, auth, params, query, override)
	if status/100 != 2 {
		d.t.Fatalf("%s: %d %v", opID, status, got)
	}
	d.done[opID] = true
	return got
}

// call2 runs an operation again, for a second resource, and answers its ID.
func (d *docsRun) call2(t *testing.T, opID string, params map[string]string, override func(map[string]any)) string {
	t.Helper()
	status, got, _ := d.call(opID, authSession, params, nil, override)
	if status/100 != 2 {
		t.Fatalf("%s again: %d %v", opID, status, got)
	}
	return got["id"].(string)
}

// requireEveryOperation: every public operation had its step.
func (d *docsRun) requireEveryOperation(t *testing.T) {
	t.Helper()
	var missing []string
	for id := range d.ops {
		if !d.done[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("public operations whose example never ran: %v", missing)
	}
	t.Logf("all %d public operations ran their examples", len(d.done))
}

// enrolTOTP enrols the session's user in TOTP (the step-up just taken
// allows it) and answers its codes.
func enrolTOTP(t *testing.T, r http.Handler, session string) *totpCodes {
	t.Helper()
	status, body := gwDoJSON(t, r, http.MethodPost, "/v1/auth/totp-enrollments", session, nil, "docs-totp-enrol")
	if status != http.StatusOK {
		t.Fatalf("totp enrolment: %d %v", status, body)
	}
	key, err := otp.NewKeyFromURL(body["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	codes := &totpCodes{secret: key.Secret()}
	if status, got := gwDoJSON(t, r, http.MethodPost, "/v1/auth/totp-enrollments/confirmation", session,
		map[string]string{"code": codes.next(t)}, "docs-totp-confirm"); status != http.StatusOK {
		t.Fatalf("totp confirmation: %d %v", status, got)
	}
	return codes
}

// setUpPaybill registers VASPRO's paybill with the ops CLI, as the
// Phase 5 gate does.
func setUpPaybill(t *testing.T, root, dsn, kms, identityGRPC, railURL string) {
	t.Helper()
	vaspro := filepath.Join(t.TempDir(), "vaspro")
	build := exec.Command("go", "build", "-o", vaspro, "./tools/vaspro") //nolint:gosec // fixed "go build" into our own t.TempDir()
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./tools/vaspro: %v\n%s", err, out)
	}
	env := []string{
		"PAYMENTS_DATABASE_URL=" + dsn, "PAYMENTS_IDENTITY_GRPC_ADDR=" + identityGRPC,
		"PAYMENTS_CREDENTIALS_KMS_KEY=" + kms, "PAYMENTS_CREDENTIAL_FINGERPRINT_KEY=" + randomBase64Key(t),
		"DARAJA_BASE_URL=" + railURL,
	}
	out := runPaymentsCLI(t, vaspro, env, "", "add-rail-account", "-by", "ops1@example.com",
		"-rail", "mpesa_ke", "-number", gateDaraja.ShortCode, "-name", "VASPRO")
	m := regexp.MustCompile(`id ([0-9a-f-]{36})`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no paybill ID in %q", out)
	}
	for kind, secret := range map[string]string{"app_key": gateDaraja.ConsumerKey, "app_secret": gateDaraja.ConsumerSecret, "passkey": gateDaraja.Passkey} {
		runPaymentsCLI(t, vaspro, env, secret, "set-rail-credential", "-by", "ops1@example.com", "-account", m[1], "-kind", kind)
	}
	runPaymentsCLI(t, vaspro, env, "", "verify-rail-account", "-by", "ops1@example.com", "-account", m[1])
}

// startSnippetReceiver runs docs/webhooks/verify/go's test receiver,
// which verifies every delivery with the snippet and echoes challenges.
func startSnippetReceiver(t *testing.T, root, addr, secret string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "testreceiver")
	build := exec.Command("go", "build", "-o", bin, "./testreceiver") //nolint:gosec // fixed "go build" into our own t.TempDir()
	build.Dir = filepath.Join(root, "docs/webhooks/verify/go")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build the snippet's testreceiver: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "-addr", addr, "-secret", secret) //nolint:gosec // our own binary
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	eventually(t, "the receiver to listen", 10*time.Second, func() bool {
		resp, err := http.Get("http://" + addr + "/received") //nolint:gosec,noctx // the test's own receiver
		if err == nil {
			_ = resp.Body.Close()
		}
		return err == nil
	})
}

// postUpload posts a file through an upload ticket's signed form.
func postUpload(t *testing.T, ticket map[string]any, body string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range ticket["fields"].(map[string]any) {
		_ = mw.WriteField(k, v.(string))
	}
	fw, err := mw.CreateFormFile("file", "recipients.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(body))
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, ticket["url"].(string), &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own object storage
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("the upload answered %d", resp.StatusCode)
	}
}

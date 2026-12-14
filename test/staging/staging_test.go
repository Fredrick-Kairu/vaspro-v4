//go:build staging

// Package staging starts the compose staging profile (task 8.7, ADR 0016)
// from the built images and checks it works as a whole: `make
// test-staging`, and CI's staging job.
package staging

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestStagingProfile_StartsAndServes: every service from its image,
// migrated by vaspro-migrate and connected as its own login role, becomes
// ready; then a person signs up, verifies their email (the code from
// Mailpit), sets a password and signs in through the gateway, creates an
// account, and reads its go-live checklist, which accounts works out by
// asking the ledger and webhooks over gRPC.
func TestStagingProfile_StartsAndServes(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	run(t, root, nil, "make", "images")
	envFile := filepath.Join(t.TempDir(), "staging.env")
	run(t, root, nil, "./deploy/compose/staging-env.sh", envFile)

	ports := map[string]string{}
	for _, p := range []string{"POSTGRES_PORT", "REDIS_PORT", "NATS_PORT", "NATS_MONITOR_PORT", "RABBITMQ_PORT", "RABBITMQ_UI_PORT",
		"CLICKHOUSE_HTTP_PORT", "CLICKHOUSE_PORT", "S3_PORT", "S3_UI_PORT", "CLAMAV_PORT", "SMTP_PORT", "MAILPIT_PORT",
		"GRAFANA_PORT", "OTLP_GRPC_PORT", "OTLP_HTTP_PORT", "GATEWAY_PORT",
		"IDENTITY_HTTP_PORT", "ACCOUNTS_HTTP_PORT", "LEDGER_HTTP_PORT", "PAYMENTS_HTTP_PORT",
		"WEBHOOKS_HTTP_PORT", "CONTACTS_HTTP_PORT", "MESSAGING_HTTP_PORT", "BILLING_HTTP_PORT", "APPLICATIONS_HTTP_PORT", "GOTENBERG_PORT"} {
		ports[p] = freePort(t)
	}
	env := []string{}
	for k, v := range ports {
		env = append(env, k+"="+v)
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	compose := []string{"compose", "-p", "vaspro-staging-" + hex.EncodeToString(suffix),
		"-f", "deploy/compose/docker-compose.yml", "-f", "deploy/compose/staging.yml", "--env-file", envFile, "--profile", "staging"}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command("docker", append(compose, "logs", "--no-color", "--tail", "60", //nolint:gosec // the test's own compose call
				"migrate", "identity", "accounts", "ledger", "payments", "webhooks", "contacts", "messaging", "billing", "applications", "gateway")...).CombinedOutput()
			t.Logf("the services' logs:\n%s", out)
		}
		_ = exec.Command("docker", append(compose, "down", "-v", "--remove-orphans")...).Run() //nolint:gosec // the test's own compose call
	})
	run(t, root, env, "docker", append(compose, "up", "-d",
		"migrate", "identity", "accounts", "ledger", "payments", "webhooks", "contacts", "messaging", "billing", "applications", "gateway")...)

	for _, svc := range []string{"IDENTITY", "ACCOUNTS", "LEDGER", "PAYMENTS", "WEBHOOKS", "CONTACTS", "MESSAGING", "BILLING", "APPLICATIONS", "GATEWAY"} {
		port := ports[svc+"_HTTP_PORT"]
		if svc == "GATEWAY" {
			port = ports["GATEWAY_PORT"]
		}
		eventually(t, strings.ToLower(svc)+" ready", 6*time.Minute, func() bool {
			resp, err := http.Get("http://127.0.0.1:" + port + "/readyz") //nolint:gosec,noctx // the test's own stack
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		})
	}

	gw := "http://127.0.0.1:" + ports["GATEWAY_PORT"]
	mail := mailpit{base: "http://127.0.0.1:" + ports["MAILPIT_PORT"]}
	email := "staging-" + hex.EncodeToString(suffix) + "@example.com"
	call(t, gw, http.MethodPost, "/v1/auth/signups", "", map[string]any{"email": email, "full_name": "Staging Check"}, http.StatusAccepted)
	call(t, gw, http.MethodPost, "/v1/auth/email-verifications", "", map[string]any{"email": email, "code": mail.code(t, email, 1)}, http.StatusOK)
	call(t, gw, http.MethodPost, "/v1/auth/password-resets", "", map[string]any{"email": email}, http.StatusAccepted)
	call(t, gw, http.MethodPost, "/v1/auth/password-reset-confirmations", "",
		map[string]any{"email": email, "code": mail.code(t, email, 2), "new_password": "a-strong-password"}, http.StatusOK)
	session := call(t, gw, http.MethodPost, "/v1/auth/sessions", "", map[string]any{"email": email, "password": "a-strong-password"}, http.StatusOK)
	token, _ := session["session_token"].(string)
	if token == "" {
		t.Fatalf("signed in without a session token: %v", session)
	}
	account := call(t, gw, http.MethodPost, "/v1/accounts/tenants", token, map[string]any{"display_name": "Staging Check", "country_code": "KE"}, http.StatusCreated)
	id, _ := account["id"].(string)
	checklist := call(t, gw, http.MethodGet, "/v1/accounts/tenants/"+id+"/go-live", token, nil, http.StatusOK)
	if checklist["complete"] != false || len(checklist["items"].([]any)) != 4 {
		t.Fatalf("a new account's go-live checklist: %v", checklist)
	}
}

func run(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...) //nolint:gosec // the test's own build and compose steps
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(2 * time.Second)
	}
}

// call sends a JSON request through the gateway, every write with an
// Idempotency-Key, and wants the status.
func call(t *testing.T, base, method, path, token string, body map[string]any, want int) map[string]any {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if method != http.MethodGet {
		key := make([]byte, 8)
		_, _ = rand.Read(key)
		req.Header.Set("Idempotency-Key", hex.EncodeToString(key))
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own stack
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	out := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// mailpit reads the codes identity emails, through Mailpit's API.
type mailpit struct{ base string }

var sixDigits = regexp.MustCompile(`\b\d{6}\b`)

// code waits for the nth message to email and answers its code.
func (m mailpit) code(t *testing.T, email string, nth int) string {
	t.Helper()
	var id string
	eventually(t, fmt.Sprintf("email %d to %s", nth, email), time.Minute, func() bool {
		var list struct {
			Messages []struct {
				ID string `json:"ID"`
				To []struct {
					Address string `json:"Address"`
				} `json:"To"`
			} `json:"messages"`
		}
		if !m.get("/api/v1/messages", &list) {
			return false
		}
		var mine []string // newest first
		for _, msg := range list.Messages {
			for _, to := range msg.To {
				if strings.EqualFold(to.Address, email) {
					mine = append(mine, msg.ID)
				}
			}
		}
		if len(mine) < nth {
			return false
		}
		id = mine[0]
		return true
	})
	var msg struct {
		Text string `json:"Text"`
	}
	if !m.get("/api/v1/message/"+id, &msg) {
		t.Fatalf("reading message %s", id)
	}
	c := sixDigits.FindString(msg.Text)
	if c == "" {
		t.Fatalf("no code in the email: %q", msg.Text)
	}
	return c
}

func (m mailpit) get(path string, into any) bool {
	resp, err := http.Get(m.base + path) //nolint:gosec,noctx // the test's own Mailpit
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(into) == nil
}

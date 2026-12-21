//go:build contract

package contract

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// stagingOutside are the Secrets' values that come from someone else
// (Safaricom, the SMS engine's owners), so the script leaves them empty.
var stagingOutside = []string{"PAYMENTS_DARAJA_CALLBACK_CIDRS", "MESSAGING_ENGINE_AMQP_URL", "MESSAGING_DLR_SOURCE_CIDRS"}

// stagingKeys are the 32-byte keys: every other generated value is a
// password, a name or a URL.
var stagingKeys = regexp.MustCompile(`_(KMS_KEY|SIGNING_KEY|SECRET|DOWNLOAD_KEY|HASH_KEY|TOKEN_KEY|FINGERPRINT_KEY)$`)

// TestStagingSecretsScript: deploy/k8s/staging-secrets.sh writes one env
// file per Secret in the runbook's table, with exactly the keys the
// runbook names; fresh random keys and passwords; database, ClickHouse
// and object-storage values that agree with the passwords and identities
// it made; the outside values empty; files only their owner can read;
// and it never overwrites a run already there.
func TestStagingSecretsScript(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	want := runbookSecrets(t, filepath.Join(root, "docs/runbooks/staging.md"))
	out := filepath.Join(t.TempDir(), "secrets")
	runStagingSecrets(t, root, out)

	got := map[string]map[string]string{}
	for name, keys := range want {
		if name == "vaspro-tls" || name == "vaspro-object-storage" {
			continue // a certificate, and s3.json (checked below)
		}
		env := readEnvFile(t, filepath.Join(out, name+".env"))
		got[name] = env
		var names []string
		for k := range env {
			names = append(names, k)
		}
		slices.Sort(names)
		slices.Sort(keys)
		if !slices.Equal(names, keys) {
			t.Errorf("%s.env has %v, the runbook names %v", name, names, keys)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "vaspro-tls.env")); err == nil {
		t.Error("vaspro-tls.env was written: the certificate is the host's, not generated")
	}

	all := map[string]string{}
	for _, env := range got {
		for k, v := range env {
			all[k] = v
		}
	}
	for k, v := range all {
		switch {
		case slices.Contains(stagingOutside, k):
			if v != "" {
				t.Errorf("%s = %q, want it left empty for its owner", k, v)
			}
		case stagingKeys.MatchString(k):
			if b, err := base64.StdEncoding.DecodeString(v); err != nil || len(b) != 32 {
				t.Errorf("%s isn't 32 random bytes in base64 (%d bytes, %v)", k, len(b), err)
			}
		case strings.HasSuffix(k, "_PASSWORD"):
			if !regexp.MustCompile(`^[0-9a-f]{48}$`).MatchString(v) {
				t.Errorf("%s isn't 24 random bytes in hex", k)
			}
		case v == "":
			t.Errorf("%s is empty", k)
		}
	}

	pg := got["vaspro-postgres"]
	db := pg["POSTGRES_DB"]
	checkURL(t, "MIGRATE_DATABASE_URL", all["MIGRATE_DATABASE_URL"], "postgres", pg["POSTGRES_USER"], pg["POSTGRES_PASSWORD"], "postgres:5432", "/"+db)
	ch := got["vaspro-clickhouse"]
	for _, k := range []string{"MIGRATE_CLICKHOUSE_URL", "WEBHOOKS_CLICKHOUSE_URL"} {
		checkURL(t, k, all[k], "clickhouse", ch["CLICKHOUSE_USER"], ch["CLICKHOUSE_PASSWORD"], "clickhouse:9000", "/"+ch["CLICKHOUSE_DB"])
	}
	for k, v := range all {
		svc, ok := strings.CutSuffix(k, "_DATABASE_URL")
		if !ok || svc == "MIGRATE" {
			continue
		}
		schema := strings.ToLower(svc)
		u := checkURL(t, k, v, "postgres", "vaspro_"+schema, all["MIGRATE_"+svc+"_PASSWORD"], "postgres:5432", "/"+db)
		if u != nil && u.Query().Get("search_path") != schema+",public" {
			t.Errorf("%s's search_path is %q, want %s,public", k, u.Query().Get("search_path"), schema)
		}
	}

	var s3 struct {
		Identities []struct {
			Credentials []struct{ AccessKey, SecretKey string }
		}
	}
	raw, err := os.ReadFile(filepath.Join(out, "vaspro-object-storage", "s3.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &s3); err != nil {
		t.Fatalf("s3.json: %v", err)
	}
	for _, svc := range []string{"CONTACTS", "BILLING"} {
		access, secret := all[svc+"_OBJECT_STORAGE_ACCESS_KEY"], all[svc+"_OBJECT_STORAGE_SECRET_KEY"]
		found := false
		for _, id := range s3.Identities {
			for _, c := range id.Credentials {
				found = found || (c.AccessKey == access && c.SecretKey == secret)
			}
		}
		if !found || access == "" || secret == "" {
			t.Errorf("s3.json has no identity with %s's object-storage key", svc)
		}
	}
	if all["CONTACTS_OBJECT_STORAGE_ACCESS_KEY"] == all["BILLING_OBJECT_STORAGE_ACCESS_KEY"] {
		t.Error("contacts and billing share an object-storage identity")
	}

	err = filepath.Walk(out, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want 0600", p, fi.Mode().Perm())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// A second run is fresh; a run into the same folder is refused.
	again := filepath.Join(t.TempDir(), "secrets")
	runStagingSecrets(t, root, again)
	if readEnvFile(t, filepath.Join(again, "vaspro-identity.env"))["IDENTITY_TOTP_KMS_KEY"] == all["IDENTITY_TOTP_KMS_KEY"] {
		t.Error("two runs made the same key")
	}
	before, _ := os.ReadFile(filepath.Join(out, "vaspro-identity.env"))
	if err := exec.Command(filepath.Join(root, "deploy/k8s/staging-secrets.sh"), out).Run(); err == nil {
		t.Error("a run into an existing folder succeeded; it must refuse")
	}
	if after, _ := os.ReadFile(filepath.Join(out, "vaspro-identity.env")); !bytes.Equal(before, after) {
		t.Error("a refused run changed the existing files")
	}
}

// runbookSecrets reads the runbook's Secrets table: each Secret's name and
// the setting names its row puts in backticks.
func runbookSecrets(t *testing.T, path string) map[string][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	row := regexp.MustCompile("^\\| `(vaspro-[a-z-]+)` \\| (.*)\\|$")
	name := regexp.MustCompile("`([A-Z][A-Z0-9_]+)`")
	out := map[string][]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := row.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		keys := []string{}
		for _, k := range name.FindAllStringSubmatch(m[2], -1) {
			keys = append(keys, k[1])
		}
		out[m[1]] = keys
	}
	if len(out) < 10 {
		t.Fatalf("found %d Secrets in the runbook's table; has its layout changed?", len(out))
	}
	return out
}

func runStagingSecrets(t *testing.T, root, out string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(root, "deploy/k8s/staging-secrets.sh"), out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("staging-secrets.sh: %v\n%s", err, b)
	} else if bytes.Contains(b, []byte(readEnvFile(t, filepath.Join(out, "vaspro-postgres.env"))["POSTGRES_PASSWORD"])) {
		t.Error("staging-secrets.sh printed a secret")
	}
}

// readEnvFile reads KEY=value lines, as kubectl's --from-env-file does.
func readEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: %q isn't KEY=value", path, line)
		}
		env[k] = v
	}
	return env
}

func checkURL(t *testing.T, name, raw, scheme, user, password, host, path string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return nil
	}
	pw, _ := u.User.Password()
	if u.Scheme != scheme || u.User.Username() != user || pw != password || password == "" || u.Host != host || u.Path != path {
		t.Errorf("%s doesn't match its Secret's user, password, host or database", name)
	}
	return u
}

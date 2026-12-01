package v3

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// These tests read MANIFEST.md and scan every sample's bytes, but none
// uses a sample as a contract, so they run in `make test`.

// TestSamples_NoPersonalDataOrCredentials: no committed sample holds a
// phone number outside the reserved range, or a credential that isn't
// all X (README's anonymisation rules; CLAUDE.md).
func TestSamples_NoPersonalDataOrCredentials(t *testing.T) {
	root, err := Root()
	if err != nil {
		t.Fatal(err)
	}
	findings, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("%s", f)
	}
}

// TestManifest_ListsEveryFileAndNothingElse: every sample has a status,
// and every status names a file, so a provisional sample can't slip
// past the build tag by being missing from the manifest.
func TestManifest_ListsEveryFileAndNothingElse(t *testing.T) {
	root, err := Root()
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	var onDisk []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir() && rel == "tools":
			return filepath.SkipDir
		case d.IsDir(), rel == "README.md", rel == "MANIFEST.md":
			return nil
		}
		onDisk = append(onDisk, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range onDisk {
		if _, ok := m[rel]; !ok {
			t.Errorf("%s has no row in MANIFEST.md", rel)
		}
	}
	for rel := range m {
		if !slices.Contains(onDisk, rel) {
			t.Errorf("MANIFEST.md lists %s, which doesn't exist", rel)
		}
	}
}

func TestParseManifest(t *testing.T) {
	m, err := ParseManifest([]byte(`# Manifest

| File | Status | Source |
|---|---|---|
| queues/a.message.json | derived-from-code | x |
| ` + "`dlr/b.json`" + ` | **MISSING** | y |
| dlr/c.query.txt | captured (2026-12-01, ops) | z |
`))
	if err != nil {
		t.Fatal(err)
	}
	want := Manifest{
		"queues/a.message.json": "derived-from-code",
		"dlr/b.json":            "MISSING",
		"dlr/c.query.txt":       "captured (2026-12-01, ops)",
	}
	if len(m) != len(want) {
		t.Fatalf("got %v, want %v", m, want)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s: %q, want %q", k, m[k], v)
		}
	}
	if !m.Captured("dlr/c.query.txt") || m.Captured("queues/a.message.json") || m.Captured("dlr/b.json") {
		t.Errorf("Captured is wrong: %v", m)
	}

	refused := map[string]string{
		"no rows":        "| File | Status |\n|---|---|\n",
		"wrong header":   "| Name | State |\n|---|---|\n| a | captured |\n",
		"one column":     "| File | Status |\n|---|---|\n| a |\n",
		"no status":      "| File | Status |\n|---|---|\n| a |  |\n",
		"listed twice":   "| File | Status |\n|---|---|\n| a | MISSING |\n| a | captured |\n",
		"nothing at all": "",
	}
	for name, in := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseManifest([]byte(in)); err == nil {
				t.Fatalf("ParseManifest accepted %q", in)
			}
		})
	}
}

// TestCheckUse is the gate behind every loader: a provisional sample
// needs the contract_provisional build, a captured one doesn't, and a
// sample not in the manifest is never read.
func TestCheckUse(t *testing.T) {
	m := Manifest{
		"queues/a.message.json": "derived-from-code",
		"dlr/b.json":            "MISSING",
		"dlr/c.query.txt":       "captured (2026-12-01, ops)",
	}
	cases := []struct {
		name        string
		rel         string
		provisional bool
		ok          bool
	}{
		{"captured, in the plain build", "dlr/c.query.txt", false, true},
		{"captured, in the provisional build", "dlr/c.query.txt", true, true},
		{"derived from code, in the plain build", "queues/a.message.json", false, false},
		{"derived from code, in the provisional build", "queues/a.message.json", true, true},
		{"missing, in the plain build", "dlr/b.json", false, false},
		{"not in the manifest", "dlr/d.json", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkUse(m, tc.rel, tc.provisional)
			if (err == nil) != tc.ok {
				t.Fatalf("checkUse(%s, provisional=%v) = %v, want ok=%v", tc.rel, tc.provisional, err, tc.ok)
			}
		})
	}
}

func TestParseRequest(t *testing.T) {
	t.Run("a GET line", func(t *testing.T) {
		r, err := ParseRequest([]byte("GET /v3/callback/create?type=16&dlrvalue=NACK%2FREJECTED&message_id=5000000013\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.Method != "GET" || r.Path != "/v3/callback/create" {
			t.Fatalf("got %s %s", r.Method, r.Path)
		}
		if r.RawQuery != "type=16&dlrvalue=NACK%2FREJECTED&message_id=5000000013" {
			t.Fatalf("RawQuery = %q: it must be kept exactly as written", r.RawQuery)
		}
		if r.Query.Get("dlrvalue") != "NACK/REJECTED" || r.Query.Get("type") != "16" {
			t.Fatalf("Query = %v", r.Query)
		}
		if r.Body != nil || r.Form != nil {
			t.Fatalf("a GET line has no body: %q %v", r.Body, r.Form)
		}
	})
	t.Run("a form POST", func(t *testing.T) {
		r, err := ParseRequest([]byte("POST /smpp/api/create\nContent-Type: application/x-www-form-urlencoded\n\nusername=XXXX&source=TESTSENDER&message=a+b\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.Method != "POST" || r.Path != "/smpp/api/create" || r.Header.Get("content-type") != "application/x-www-form-urlencoded" {
			t.Fatalf("got %+v", r)
		}
		if string(r.Body) != "username=XXXX&source=TESTSENDER&message=a+b" {
			t.Fatalf("Body = %q", r.Body)
		}
		if r.Form.Get("message") != "a b" || r.Form.Get("username") != "XXXX" {
			t.Fatalf("Form = %v", r.Form)
		}
	})
	for name, in := range map[string]string{
		"empty":           "",
		"no path":         "GET\n",
		"not a path":      "GET http://example.test/x\n",
		"a space in path": "GET /a b\n",
		"a bad header":    "POST /x\nno colon here\n\nbody",
		"a bad query":     "GET /x?a=%zz\n",
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			if r, err := ParseRequest([]byte(in)); err == nil {
				t.Fatalf("ParseRequest(%q) = %+v", in, r)
			}
		})
	}
}

// TestScan checks the guard itself on files written for it, so it's seen
// to catch what it must (and the real folder's pass means something).
func TestScan(t *testing.T) {
	cases := []struct {
		name  string
		file  string
		body  string
		found string // a substring of the finding; "" means clean
	}{
		{"a reserved number", "q.message.json", `{"recipients":"254700000001","msisdn":"254700000099,254700000042"}`, ""},
		{"a real-looking 2547 number", "q.message.json", `{"recipients":"254712345678"}`, "phone"},
		{"a 2541 number", "q.message.json", `{"recipients":"254110000001"}`, "phone"},
		{"a +254 number", "a.json", `{"PhoneNumber":"+254700000100"}`, "phone"},
		{"a local 07 number", "d.query.txt", "GET /x?MSISDN=0712345678\n", "phone"},
		{"a number as a JSON number", "a.json", `{"MSISDN":254722000000}`, "phone"},
		{"below the reserved range", "a.json", `{"to":"254700000000"}`, "phone"},
		{"just above the reserved range", "a.json", `{"to":"254700000100"}`, "phone"},
		{"in a comma list", "a.json", `{"msisdn":"254700000001,254799999999"}`, "phone"},
		{"url-encoded in a query", "d.query.txt", "GET /x?dlr=https%3A%2F%2Fx.test%2F%3Fto%3D254712345678\n", "phone"},
		{"in a README", "README.md", "call 0712345678", "phone"},
		{"a correlator is not a number to hide", "a.json", `{"outbox_id":"5000000001","correlator":"100000000000000"}`, ""},
		{"a timestamp is not a number to hide", "a.json", `{"timeStamp":"2026112391500","TransTime":"20191122063845"}`, ""},
		{"a longer run containing a number", "a.json", `{"x":"12547123456789"}`, ""},
		{"a redacted password", "a.json", `{"password":"XXXXXXXX","userName":"XXXX"}`, ""},
		{"an empty token", "a.json", `{"token":""}`, ""},
		{"a password", "a.json", `{"password":"hunter22"}`, "password"},
		{"a nested user name", "a.json", `{"dataSet":[{"userName":"vaspro_bulk"}]}`, "userName"},
		{"a token as a number", "a.json", `{"token":12345}`, "token"},
		{"a mixed key spelling", "a.json", `{"Consumer-Secret":"abc"}`, "Consumer-Secret"},
		{"v3's auth_token constant", "a.json", `{"auth_token":"auth_token_api"}`, ""},
		{"another auth_token value", "a.json", `{"auth_token":"s3cr3t"}`, "auth_token"},
		{"a Daraja parameter pair", "a.json", `{"Result":{"ResultParameters":{"ResultParameter":[{"Key":"SecurityCredential","Value":"abc"}]}}}`, "SecurityCredential"},
		{"a redacted Daraja pair", "a.json", `{"P":[{"Name":"InitiatorName","Value":"XXXX"}]}`, ""},
		{"a password in a query", "g.query.txt", "GET /cgi-bin/sendsms?username=XXXX&password=kannel1\n", "password"},
		{"a password in a form", "s.form.txt", "POST /smpp/api/create\nContent-Type: application/x-www-form-urlencoded\n\npassword=abc\n", "password"},
		{"a bearer header", "r.form.txt", "POST /x\nAuthorization: Bearer abc.def\n\n", "Authorization"},
		{"a redacted bearer header", "r.form.txt", "POST /x\nAuthorization: Bearer XXXXXXX\n\n", ""},
		{"broken JSON", "a.json", `{"a":`, "not valid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, tc.file), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			findings, err := Scan(root)
			if err != nil {
				t.Fatal(err)
			}
			if tc.found == "" {
				if len(findings) != 0 {
					t.Fatalf("expected clean, got %v", findings)
				}
				return
			}
			if len(findings) != 1 || !strings.Contains(findings[0].What, tc.found) {
				t.Fatalf("expected one finding about %q, got %v", tc.found, findings)
			}
			if strings.Contains(findings[0].String(), "hunter22") || strings.Contains(findings[0].String(), "712345678") {
				t.Fatalf("the finding repeats the value: %s", findings[0])
			}
		})
	}

	t.Run("tools/ is skipped", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "tools"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "tools", "anonymise.py"), []byte(`PHONE = "0712345678"; password="x"`), 0o600); err != nil {
			t.Fatal(err)
		}
		if findings, err := Scan(root); err != nil || len(findings) != 0 {
			t.Fatalf("tools/ should be skipped: %v %v", findings, err)
		}
	})
}

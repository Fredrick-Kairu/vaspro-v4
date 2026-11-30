package v3

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
)

// The rules test/contract/v3/README.md sets for every committed sample,
// checked by TestSamples_NoPersonalDataOrCredentials. They mirror
// tools/anonymise.py, which applies them to a capture.

// A Kenyan mobile in any of the forms anonymise.py rewrites: 2547…,
// 2541…, +254…, 07… or 01…, nine digits after the prefix's 7 or 1.
var kenyanMobile = regexp.MustCompile(`^(?:254|0)[17][0-9]{8}$`)

// reservedNumber is the test range samples may use.
var reservedNumber = regexp.MustCompile(`^2547000000(?:0[1-9]|[1-9][0-9])$`)

var digitRun = regexp.MustCompile(`[0-9]+`)

// credentialKeys are field, parameter and header names whose values are
// credentials, compared lower-case without _ or -. anonymise.py's
// SECRET_KEYS, plus the other names credentials go by.
var credentialKeys = map[string]bool{
	"password": true, "pass": true, "passwd": true, "pwd": true,
	"token": true, "accesstoken": true, "authtoken": true, "bearer": true,
	"apikey": true, "secret": true, "clientsecret": true,
	"username": true, "user": true, "authorization": true,
	"securitycredential": true, "initiatorname": true, "initiatorpassword": true,
	"consumerkey": true, "consumersecret": true, "passkey": true,
}

// keptValues are v3 constants under a credential key that aren't secrets
// (findings §3.1: auth_token is always "auth_token_api" or "auth_token"),
// as anonymise.py's KEEP_VALUES. A capture must carry them as v3 sends
// them.
var keptValues = map[string]bool{"auth_token_api": true, "auth_token": true}

// Finding is one rule broken in one file. It never repeats the value.
type Finding struct {
	File string // relative to the scanned folder, with slashes
	What string
}

func (f Finding) String() string { return f.File + ": " + f.What }

// Scan checks every file under root, except tools/, for a phone number
// outside 254700000001–254700000099 and for a credential that isn't all X.
func Scan(root string) ([]Finding, error) {
	var out []Finding
	fsys := os.DirFS(root)
	err := fs.WalkDir(fsys, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel == "tools" {
				return fs.SkipDir
			}
			return nil
		}
		b, err := fs.ReadFile(fsys, rel)
		if err != nil {
			return err
		}
		for _, what := range scanFile(rel, b) {
			out = append(out, Finding{File: rel, What: what})
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, err
}

func scanFile(rel string, b []byte) []string {
	var out []string
	if n := phonesOutsideRange(string(b)); n > 0 {
		out = append(out, fmt.Sprintf("%d phone number(s) outside 254700000001–254700000099", n))
	}
	switch {
	case strings.HasSuffix(rel, ".json"):
		v, err := DecodeJSON(b)
		if err != nil {
			return append(out, "not valid JSON: "+err.Error())
		}
		out = append(out, jsonCredentials(v, "")...)
	case strings.HasSuffix(rel, ".query.txt"), strings.HasSuffix(rel, ".form.txt"):
		r, err := ParseRequest(b)
		if err != nil {
			return append(out, "not a request: "+err.Error())
		}
		out = append(out, valuesCredentials("query", r.Query)...)
		out = append(out, valuesCredentials("form", r.Form)...)
		for name, vals := range r.Header {
			for _, v := range vals {
				if isCredentialKey(name) && !redacted(stripScheme(v)) {
					out = append(out, fmt.Sprintf("header %s isn't all X", name))
				}
			}
		}
	}
	return out
}

// phonesOutsideRange counts the runs of digits that read as a Kenyan
// mobile outside the reserved range. A run is whole: digits on either
// side make it something else (a correlator, a timestamp).
func phonesOutsideRange(s string) int {
	n := 0
	for _, run := range digitRun.FindAllString(s, -1) {
		if kenyanMobile.MatchString(run) && !reservedNumber.MatchString(run) {
			n++
		}
	}
	return n
}

func isCredentialKey(k string) bool {
	k = strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(k))
	return credentialKeys[k]
}

// redacted is all X, or empty (nothing to hide).
func redacted(v string) bool {
	return strings.Trim(v, "X") == ""
}

func stripScheme(v string) string {
	for _, scheme := range []string{"Bearer ", "Basic "} {
		if rest, ok := strings.CutPrefix(v, scheme); ok {
			return rest
		}
	}
	return v
}

// jsonCredentials walks a JSON value. Daraja's [{"Key"|"Name": k,
// "Value": v}] lists name their value by the label.
func jsonCredentials(v any, path string) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		label, isPair := pairLabel(v)
		for k, child := range v {
			key := k
			if isPair && k == "Value" {
				key = label
			}
			p := path + "." + k
			if isCredentialKey(key) {
				if s, ok := child.(string); !ok || (!redacted(s) && !keptValues[s]) {
					out = append(out, fmt.Sprintf("%s (%s) isn't all X", p, key))
				}
				continue
			}
			out = append(out, jsonCredentials(child, p)...)
		}
	case []any:
		for i, child := range v {
			out = append(out, jsonCredentials(child, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

func pairLabel(m map[string]any) (string, bool) {
	if _, ok := m["Value"]; !ok {
		return "", false
	}
	for _, k := range []string{"Name", "Key"} {
		if s, ok := m[k].(string); ok {
			return s, true
		}
	}
	return "", false
}

func valuesCredentials(where string, vals url.Values) []string {
	var out []string
	for k, vs := range vals {
		for _, v := range vs {
			if isCredentialKey(k) && !redacted(v) && !keptValues[v] {
				out = append(out, fmt.Sprintf("%s parameter %s isn't all X", where, k))
			}
		}
	}
	return out
}

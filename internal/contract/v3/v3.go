// Package v3 loads the v3 contract samples in test/contract/v3 (ADR 0014,
// ROADMAP §8.5), for the tests that compare v4's hand-offs and DLR
// handling with what v3 sends and receives.
//
// Most samples are still provisional: derived from the v3 code, not
// captured from production (test/contract/v3/MANIFEST.md). A test that
// reads a sample whose status isn't "captured" must carry the build tag
// contract_provisional, so `make test` never relies on a guess; the
// loaders fail the test otherwise. `make test-contract-provisional` runs
// them.
package v3

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Dir is the samples' folder, relative to the repository root.
const Dir = "test/contract/v3"

// StatusCaptured is the MANIFEST status prefix of a real, anonymised
// capture ("captured (date, who)").
const StatusCaptured = "captured"

// Root finds the samples' folder from the test's working directory by
// walking up to go.mod.
func Root() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, filepath.FromSlash(Dir)), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("contract/v3: go.mod not found above the working directory")
		}
		dir = parent
	}
}

// Manifest maps each sample's path (relative to Dir, with slashes) to its
// status in MANIFEST.md, without emphasis: "derived-from-code",
// "from-public-docs", "MISSING", "captured (2026-12-01, …)".
type Manifest map[string]string

// Captured reports whether the sample is a real capture.
func (m Manifest) Captured(rel string) bool {
	return strings.HasPrefix(m[rel], StatusCaptured)
}

// ParseManifest reads MANIFEST.md's table: one row per sample, its path in
// the first column and its status in the second.
func ParseManifest(b []byte) (Manifest, error) {
	m := Manifest{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	header := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			return nil, fmt.Errorf("contract/v3: manifest row %q has fewer than 2 columns", line)
		}
		file := strings.Trim(strings.TrimSpace(cells[0]), "`")
		status := strings.Trim(strings.TrimSpace(cells[1]), "*")
		if header {
			if file != "File" || status != "Status" {
				return nil, fmt.Errorf("contract/v3: manifest header is %q, want File | Status | …", line)
			}
			header = false
			continue
		}
		if strings.Trim(file, "-: ") == "" { // the |---|---| separator
			continue
		}
		if status == "" {
			return nil, fmt.Errorf("contract/v3: manifest row for %s has no status", file)
		}
		if _, dup := m[file]; dup {
			return nil, fmt.Errorf("contract/v3: %s is listed twice in the manifest", file)
		}
		m[file] = status
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(m) == 0 {
		return nil, errors.New("contract/v3: manifest has no rows")
	}
	return m, nil
}

var (
	manifestOnce sync.Once
	manifest     Manifest
	manifestErr  error
)

// LoadManifest reads and parses MANIFEST.md once per test binary.
func LoadManifest() (Manifest, error) {
	manifestOnce.Do(func() {
		root, err := Root()
		if err != nil {
			manifestErr = err
			return
		}
		b, err := fs.ReadFile(os.DirFS(root), "MANIFEST.md")
		if err != nil {
			manifestErr = err
			return
		}
		manifest, manifestErr = ParseManifest(b)
	})
	return manifest, manifestErr
}

// checkUse refuses a sample that isn't in the manifest, and a provisional
// one in a build without the contract_provisional tag.
func checkUse(m Manifest, rel string, provisional bool) error {
	status, ok := m[rel]
	if !ok {
		return fmt.Errorf("contract/v3: %s isn't in MANIFEST.md; add its row first", rel)
	}
	if !m.Captured(rel) && !provisional {
		return fmt.Errorf("contract/v3: %s is %q, not captured: tag this test //go:build contract_provisional and run it with make test-contract-provisional", rel, status)
	}
	return nil
}

// read loads a sample's bytes after checking it may be used.
func read(t testing.TB, rel string) []byte {
	t.Helper()
	m, err := LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkUse(m, rel, provisionalBuild); err != nil {
		t.Fatal(err)
	}
	root, err := Root()
	if err != nil {
		t.Fatal(err)
	}
	// Through os.DirFS, so a path can't leave the samples' folder.
	b, err := fs.ReadFile(os.DirFS(root), rel)
	if err != nil {
		t.Fatalf("contract/v3: reading %s: %v", rel, err)
	}
	return b
}

// JSONSample is a JSON sample: its exact bytes, for byte-level checks, and
// its value decoded with numbers kept as json.Number, so a test can tell
// "5000000001" (a string) from 5000000001 (a number).
type JSONSample struct {
	Raw   []byte
	Value any
}

// LoadJSON loads a *.json sample: a queue message (*.message.json), an
// HTTP body (*.request.json, *.response.json) or a table such as
// dlr/expected-status-mapping.json.
func LoadJSON(t testing.TB, rel string) JSONSample {
	t.Helper()
	if !strings.HasSuffix(rel, ".json") {
		t.Fatalf("contract/v3: LoadJSON(%s): not a .json sample", rel)
	}
	b := read(t, rel)
	v, err := DecodeJSON(b)
	if err != nil {
		t.Fatalf("contract/v3: %s: %v", rel, err)
	}
	return JSONSample{Raw: b, Value: v}
}

// DecodeJSON decodes one JSON value with numbers as json.Number and
// refuses anything after it.
func DecodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

// LoadText loads a plain-text sample (*.txt other than a request), such
// as a response body, exactly as written.
func LoadText(t testing.TB, rel string) []byte {
	t.Helper()
	if !strings.HasSuffix(rel, ".txt") || strings.HasSuffix(rel, ".query.txt") || strings.HasSuffix(rel, ".form.txt") {
		t.Fatalf("contract/v3: LoadText(%s): not a plain .txt sample (requests use LoadRequest)", rel)
	}
	return read(t, rel)
}

// Request is a raw HTTP sample: a GET line (*.query.txt), or a request
// line, headers and a form body (*.form.txt).
type Request struct {
	Method string
	Path   string
	// RawQuery is the query exactly as written, percent-encoding and
	// order kept, for byte-level comparison.
	RawQuery string
	Query    url.Values
	Header   http.Header
	// Body is the body exactly as written; Form is it parsed when the
	// Content-Type is application/x-www-form-urlencoded.
	Body []byte
	Form url.Values
}

// LoadRequest loads a *.query.txt or *.form.txt sample.
func LoadRequest(t testing.TB, rel string) Request {
	t.Helper()
	if !strings.HasSuffix(rel, ".query.txt") && !strings.HasSuffix(rel, ".form.txt") {
		t.Fatalf("contract/v3: LoadRequest(%s): not a .query.txt or .form.txt sample", rel)
	}
	r, err := ParseRequest(read(t, rel))
	if err != nil {
		t.Fatalf("contract/v3: %s: %v", rel, err)
	}
	return r
}

// ParseRequest reads "METHOD /path?query", then optional header lines, a
// blank line and the body. A trailing newline after the request line or
// the body is the file's, not the request's.
func ParseRequest(b []byte) (Request, error) {
	head, body, hasBody := bytes.Cut(b, []byte("\n\n"))
	lines := strings.Split(strings.TrimRight(string(head), "\n"), "\n")
	method, target, ok := strings.Cut(strings.TrimSpace(lines[0]), " ")
	if !ok || method == "" || !strings.HasPrefix(target, "/") || strings.ContainsAny(target, " \t") {
		return Request{}, fmt.Errorf("request line %q isn't METHOD /path", lines[0])
	}
	u, err := url.ParseRequestURI(target)
	if err != nil {
		return Request{}, fmt.Errorf("request target: %w", err)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return Request{}, fmt.Errorf("query: %w", err)
	}
	r := Request{Method: method, Path: u.Path, RawQuery: u.RawQuery, Query: query, Header: http.Header{}}
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return Request{}, fmt.Errorf("header line %q has no name", line)
		}
		r.Header.Add(textproto.TrimString(name), textproto.TrimString(value))
	}
	if hasBody {
		r.Body = bytes.TrimSuffix(body, []byte("\n"))
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if r.Form, err = url.ParseQuery(string(r.Body)); err != nil {
			return Request{}, fmt.Errorf("form body: %w", err)
		}
	}
	return r, nil
}

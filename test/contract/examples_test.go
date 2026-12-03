//go:build contract

package contract

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// The specs' examples (task 8.1, OQ-39): the docs are tests. Every
// example in every operation matches its schema, and carries only the
// reserved test numbers (KE's +254700000001-099, packs/ke/sandbox.yaml).
// Every public operation also has the examples a reader needs: its body,
// and a successful answer. The public ones then run against a sandbox
// stack in the gateway's integration tests.

// kenyanMobile is a Kenyan mobile number in any common spelling.
var kenyanMobile = regexp.MustCompile(`(?:\+?254|\b0)(7\d{8}|1\d{8})\b`)

// reserved is KE's sandbox block, as the national significant number.
var reserved = regexp.MustCompile(`^7000000(0[1-9]|[1-9]\d)$`)

type example struct {
	where string // "sendMessage request" or "getMessage 200"
	value any
	media *openapi3.MediaType
	resp  bool
}

// examplesOf is every example an operation carries, request and answers.
func examplesOf(op *openapi3.Operation) []example {
	var out []example
	add := func(where string, mt *openapi3.MediaType, resp bool) {
		if mt.Example != nil {
			out = append(out, example{where, mt.Example, mt, resp})
		}
		for name, e := range mt.Examples {
			if e != nil && e.Value != nil {
				out = append(out, example{where + " (" + name + ")", e.Value.Value, mt, resp})
			}
		}
	}
	if op.RequestBody != nil && op.RequestBody.Value != nil {
		for ct, mt := range op.RequestBody.Value.Content {
			add(op.OperationID+" request "+ct, mt, false)
		}
	}
	for code, r := range op.Responses.Map() {
		if r.Value == nil {
			continue
		}
		for ct, mt := range r.Value.Content {
			add(op.OperationID+" "+code+" "+ct, mt, true)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].where < out[j].where })
	return out
}

// numbersIn is every Kenyan mobile number in v, as its national number.
func numbersIn(v any) []string {
	var out []string
	switch t := v.(type) {
	case string:
		for _, m := range kenyanMobile.FindAllStringSubmatch(t, -1) {
			out = append(out, m[1])
		}
	case map[string]any:
		for _, e := range t {
			out = append(out, numbersIn(e)...)
		}
	case []any:
		for _, e := range t {
			out = append(out, numbersIn(e)...)
		}
	}
	return out
}

func specFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../../docs/api/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".oapi-codegen.yaml") {
			out = append(out, f)
		}
	}
	return out
}

// TestExamples_MatchTheirSchemas walks every example in every spec.
func TestExamples_MatchTheirSchemas(t *testing.T) {
	total := 0
	for _, f := range specFiles(t) {
		doc := loadSpec(t, f)
		for _, item := range doc.Paths.Map() {
			for _, op := range item.Operations() {
				for _, ex := range examplesOf(op) {
					total++
					where := filepath.Base(f) + ": " + ex.where
					if ex.media.Schema == nil || ex.media.Schema.Value == nil {
						continue // a body with no schema (the DLR form, a file download)
					}
					opts := []openapi3.SchemaValidationOption{openapi3.MultiErrors()}
					if ex.resp {
						opts = append(opts, openapi3.VisitAsResponse())
					} else {
						opts = append(opts, openapi3.VisitAsRequest())
					}
					if err := ex.media.Schema.Value.VisitJSON(ex.value, opts...); err != nil {
						t.Errorf("%s doesn't match its schema: %v", where, err)
					}
					for _, n := range numbersIn(ex.value) {
						if !reserved.MatchString(n) {
							t.Errorf("%s has +254%s, outside the reserved test numbers (+254700000001-099)", where, n)
						}
					}
				}
			}
		}
	}
	if total < 100 {
		t.Fatalf("only %d examples found: is the walk broken?", total)
	}
}

// TestExamples_PublicOperationsHaveThem: a public operation shows its
// body and a successful answer.
func TestExamples_PublicOperationsHaveThem(t *testing.T) {
	doc := loadSpec(t, publicSpec)
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			name := fmt.Sprintf("%s %s (%s)", method, path, op.OperationID)
			if op.RequestBody != nil && op.RequestBody.Value != nil {
				for ct, mt := range op.RequestBody.Value.Content {
					if mt.Example == nil && len(mt.Examples) == 0 {
						t.Errorf("%s: no request example for %s", name, ct)
					}
				}
			}
			ok := false
			for code, r := range op.Responses.Map() {
				if !strings.HasPrefix(code, "2") || r.Value == nil {
					continue
				}
				if len(r.Value.Content) == 0 {
					ok = true // 204 and the like: nothing to show
				}
				for _, mt := range r.Value.Content {
					if mt.Example != nil || len(mt.Examples) > 0 {
						ok = true
					}
				}
			}
			if !ok {
				t.Errorf("%s: no example of a successful answer", name)
			}
		}
	}
}

// TestExamples_TheChecksRefuse pins the number rule.
func TestExamples_TheChecksRefuse(t *testing.T) {
	for in, want := range map[string]string{
		"+254700000001": "", "254700000099": "", "0700000055": "",
		"+254708374149": "708374149", "+254700000000": "700000000", "0711000001": "711000001", "+254700000100": "700000100",
	} {
		var bad string
		for _, n := range numbersIn(map[string]any{"to": []any{in}}) {
			if !reserved.MatchString(n) {
				bad = n
			}
		}
		if bad != want {
			t.Errorf("%s: flagged %q, want %q", in, bad, want)
		}
	}
}

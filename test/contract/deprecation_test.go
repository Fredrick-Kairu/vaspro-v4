//go:build contract

package contract

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
)

// ADR 0015 in the specs (task 8.1): a deprecated operation says when it
// was announced and when it stops working, at least 6 months apart. The
// gateway sends both as headers and lists them in GET /v1/notices.

const minNotice = 6 // months

// deprecationProblem is why op's deprecation breaks the policy; "" if it
// doesn't.
func deprecationProblem(op *openapi3.Operation) string {
	at, _ := op.Extensions["x-vaspro-deprecated-at"].(string)
	sunset, _ := op.Extensions["x-vaspro-sunset"].(string)
	if !op.Deprecated {
		if at != "" || sunset != "" {
			return "has deprecation dates but isn't deprecated: true"
		}
		return ""
	}
	a, err := time.Parse(time.DateOnly, at)
	if err != nil {
		return fmt.Sprintf("x-vaspro-deprecated-at is %q, not a date", at)
	}
	s, err := time.Parse(time.DateOnly, sunset)
	if err != nil {
		return fmt.Sprintf("x-vaspro-sunset is %q, not a date", sunset)
	}
	if s.Before(a.AddDate(0, minNotice, 0)) {
		return fmt.Sprintf("its sunset %s is less than %d months after %s", sunset, minNotice, at)
	}
	return ""
}

func TestDeprecation_EveryOperationKeepsThePolicy(t *testing.T) {
	files := append(specFiles(t), publicSpec)
	for _, f := range files {
		doc := loadSpec(t, f)
		for path, item := range doc.Paths.Map() {
			for method, op := range item.Operations() {
				if p := deprecationProblem(op); p != "" {
					t.Errorf("%s: %s %s (%s) %s", filepath.Base(f), method, path, op.OperationID, p)
				}
			}
		}
	}
}

func TestDeprecation_ThePolicyRefuses(t *testing.T) {
	mk := func(dep bool, at, sunset string) *openapi3.Operation {
		ext := map[string]any{}
		if at != "" {
			ext["x-vaspro-deprecated-at"] = at
		}
		if sunset != "" {
			ext["x-vaspro-sunset"] = sunset
		}
		return &openapi3.Operation{Deprecated: dep, Extensions: ext}
	}
	for name, c := range map[string]struct {
		op *openapi3.Operation
		ok bool
	}{
		"not deprecated":          {mk(false, "", ""), true},
		"6 months exactly":        {mk(true, "2027-01-04", "2027-07-04"), true},
		"a year":                  {mk(true, "2027-01-04", "2028-01-04"), true},
		"a day short of 6 months": {mk(true, "2027-01-04", "2027-07-03"), false},
		"no dates":                {mk(true, "", ""), false},
		"no sunset":               {mk(true, "2027-01-04", ""), false},
		"not a date":              {mk(true, "next year", "2028-01-04"), false},
		"dates but not marked":    {mk(false, "2027-01-04", "2027-07-04"), false},
	} {
		if got := deprecationProblem(c.op) == ""; got != c.ok {
			t.Errorf("%s: allowed %v, want %v (%s)", name, got, c.ok, deprecationProblem(c.op))
		}
	}
}

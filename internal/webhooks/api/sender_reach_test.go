package api_test

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// TestSender_NoClientOperationReachesIt is the isolation contract's proof
// for adapters/sender.go (test/contract/isolation_test.go): the sender
// calls clients' endpoints, and the operations that make it call
// (verifying an endpoint, a test event, a replay) are the dashboard's
// only. No webhooks operation is open to an API client; one that is
// must first show it can't reach the sender, or how it's scoped.
func TestSender_NoClientOperationReachesIt(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../../docs/api/webhooks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			n++
			sec := doc.Security
			if op.Security != nil {
				sec = *op.Security
			}
			for _, req := range sec {
				if _, ok := req["clientToken"]; ok {
					t.Errorf("%s %s (%s) is open to API clients", method, path, op.OperationID)
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("the spec has no operations: the walk proves nothing")
	}
}

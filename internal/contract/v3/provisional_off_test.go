//go:build !contract_provisional

package v3

import "testing"

// TestPlainBuild_RefusesProvisionalSamples: in `make test`'s build the
// loaders refuse a sample that isn't captured, so a test can't read one
// without the contract_provisional tag. While every sample is
// provisional, the quick-send message stands in for them all.
func TestPlainBuild_RefusesProvisionalSamples(t *testing.T) {
	m, err := LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	const rel = "queues/vaspro_quick.message.json"
	if m.Captured(rel) {
		t.Skipf("%s is captured now; pick a sample that isn't", rel)
	}
	if err := checkUse(m, rel, provisionalBuild); err == nil {
		t.Fatalf("the plain build may read %s (%s)", rel, m[rel])
	}
}

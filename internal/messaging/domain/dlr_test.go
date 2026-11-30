package domain_test

import (
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
)

// TestMapKannelDLR_UnknownTypes: a type Kannel doesn't define is never
// read as an outcome. The defined types are checked against the mapping
// file in dlr_contract_test.go (contract_provisional).
func TestMapKannelDLR_UnknownTypes(t *testing.T) {
	for _, typ := range []int{0, -1, 3, 5, 32, 17, 1 << 20} {
		if got := domain.MapKannelDLR(typ, "id:x stat:DELIVRD err:000"); got != domain.DLRUnknown {
			t.Errorf("MapKannelDLR(%d) = %s, want %s", typ, got, domain.DLRUnknown)
		}
	}
}

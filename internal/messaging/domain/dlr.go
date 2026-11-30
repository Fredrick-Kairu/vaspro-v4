package domain

// DLRStatus is what a delivery report says happened to one message at
// the operator, before 7.9 maps it to the message's status and a DLR-
// reason through the pack's tables.
type DLRStatus string

const (
	DLRDelivered DLRStatus = "delivered" // reached the handset
	DLRFailed    DLRStatus = "failed"    // final failure, or the SMSC refused it
	DLRPending   DLRStatus = "pending"   // buffered: not final yet
	DLRAccepted  DLRStatus = "accepted"  // the SMSC took it: not final yet
	DLRUnknown   DLRStatus = "unknown"   // a type Kannel doesn't define
)

// MapKannelDLR reads Kannel's %d delivery-report type (ADR 0014,
// recommendation 5): 1 delivered, 2 failed, 4 buffered, 8 accepted by the
// SMSC, 16 refused by the SMSC. Anything else is unknown, never delivered.
//
// The type alone decides. dlrvalue (%A, the SMSC's "id:… stat:… err:…"
// text, or "NACK/REJECTED") is the raw reason kept beside the status and
// mapped to a DLR- code by the pack; it never overrides the type. v3
// recorded types 2, 4 and 8 as delivered and type 2 as delivered in its
// bulk handler (findings §5.3); none of that is repeated here.
func MapKannelDLR(kannelType int, dlrvalue string) DLRStatus {
	_ = dlrvalue
	switch kannelType {
	case 1:
		return DLRDelivered
	case 2, 16:
		return DLRFailed
	case 4:
		return DLRPending
	case 8:
		return DLRAccepted
	default:
		return DLRUnknown
	}
}

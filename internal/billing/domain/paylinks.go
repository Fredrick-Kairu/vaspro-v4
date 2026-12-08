package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"time"
)

// A Pay now link's token is 32 random bytes, base64url without padding
// (43 characters); only its SHA-256 is stored (data model §6).
const payLinkTokenBytes = 32

var payLinkTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// NewPayLinkToken is a fresh token and its hash. A nil source is
// crypto/rand.
func NewPayLinkToken(random io.Reader) (token string, hash []byte, err error) {
	if random == nil {
		random = rand.Reader
	}
	b := make([]byte, payLinkTokenBytes)
	if _, err := io.ReadFull(random, b); err != nil {
		return "", nil, fmt.Errorf("domain: a pay link token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, PayLinkHash(token), nil
}

// ValidPayLinkToken: the token's shape, checked before any lookup.
func ValidPayLinkToken(token string) bool { return payLinkTokenPattern.MatchString(token) }

// PayLinkHash is what pay_links.token_hash holds for a token.
func PayLinkHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// PayLinkFacts is what a link's state depends on.
type PayLinkFacts struct {
	LinkStatus    string // active, used, revoked, expired
	ExpiresAt     time.Time
	InvoiceStatus string
	Outstanding   int64
}

// PayLinkStateOf is what a link shows (task 9.7-2): void, then revoked
// by a newer link, then paid (nothing owed), then expired, else live. A
// link stops working once its invoice is paid or voided, or it expires.
func PayLinkStateOf(f PayLinkFacts, now time.Time) string {
	switch {
	case f.InvoiceStatus == "void":
		return "void"
	case f.LinkStatus == "revoked":
		return "revoked"
	case f.LinkStatus == "used" || f.InvoiceStatus == "paid" || f.Outstanding <= 0:
		return "paid"
	case f.LinkStatus == "expired" || !now.Before(f.ExpiresAt):
		return "expired"
	case !openStatuses[f.InvoiceStatus]:
		return "paid" // a draft is never linked; anything else open is payable
	}
	return "live"
}

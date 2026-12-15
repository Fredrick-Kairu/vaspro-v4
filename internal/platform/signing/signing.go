// Package signing is VASPRO's v1 request signature (OQ-23): an
// HMAC-SHA256 of "<unix seconds>.<body>", hex, as "v1=<mac>", one value
// per key, space-separated while a key rotates. Webhooks signs its
// deliveries with it; USSD its developer callbacks (task 11.5). Each
// caller owns its keys' format and its header names.
package signing

import (
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
)

const schemeV1 = "v1="

var (
	// ErrBadSignature: no v1 value matches.
	ErrBadSignature = errors.New("signing: signature does not match")
	// ErrBadTimestamp: missing, malformed, or too far from now.
	ErrBadTimestamp = errors.New("signing: timestamp missing, malformed or outside the tolerance")
)

// SignV1 signs body at time at under each key, the current one first:
// the timestamp and the signature value.
func SignV1(keys [][]byte, at time.Time, body []byte) (timestamp, value string) {
	timestamp = strconv.FormatInt(at.Unix(), 10)
	values := make([]string, 0, len(keys))
	for _, k := range keys {
		values = append(values, schemeV1+hex.EncodeToString(vascrypto.HMACSign(k, payload(timestamp, body))))
	}
	return timestamp, strings.Join(values, " ")
}

// VerifyV1 is the receiver's check: the timestamp decimal Unix seconds
// within tolerance of now, and some v1 value in signature matching under
// key, compared in constant time. Other schemes are ignored.
func VerifyV1(key []byte, timestamp, signature string, body []byte, now time.Time, tolerance time.Duration) error {
	if timestamp == "" || strings.Trim(timestamp, "0123456789") != "" {
		return ErrBadTimestamp
	}
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrBadTimestamp
	}
	if d := now.Sub(time.Unix(unix, 0)); d > tolerance || d < -tolerance {
		return ErrBadTimestamp
	}
	p := payload(timestamp, body)
	for v := range strings.SplitSeq(signature, " ") {
		h, ok := strings.CutPrefix(v, schemeV1)
		if !ok {
			continue
		}
		mac, err := hex.DecodeString(h)
		if err != nil {
			continue
		}
		if vascrypto.HMACVerify(key, p, mac) {
			return nil
		}
	}
	return ErrBadSignature
}

func payload(timestamp string, body []byte) []byte {
	p := make([]byte, 0, len(timestamp)+1+len(body))
	p = append(p, timestamp...)
	p = append(p, '.')
	return append(p, body...)
}

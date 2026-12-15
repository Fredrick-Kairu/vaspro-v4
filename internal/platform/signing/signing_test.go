package signing_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/signing"
)

// The scheme moved from webhooks/domain (task 11.5): webhooks' own tests
// still pin its secrets and headers; these pin the scheme.

// Made-up test keys, never used anywhere real.
var (
	keyA = []byte("whsec_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8") //nolint:gosec // G101: a made-up test key. gitleaks:allow
	keyB = []byte("test-signing-key-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
)

var (
	signedAt = time.Unix(1762941600, 0)
	body     = []byte(`{"id":"evt_1","type":"wallet.credited"}`)
	tol      = 5 * time.Minute
)

// TestSignV1_GoldenVector: the same vector as webhooks' (computed with
// openssl outside Go).
func TestSignV1_GoldenVector(t *testing.T) {
	ts, v := signing.SignV1([][]byte{keyA}, signedAt, body)
	if ts != "1762941600" || v != "v1=68fc2a246be4e54f9594a280dacb0de9f0bbfe23573fac43df457366a50850e3" {
		t.Fatalf("got %s %s", ts, v)
	}
}

func TestSignV1_Rotation(t *testing.T) {
	ts, v := signing.SignV1([][]byte{keyB, keyA}, signedAt, body)
	parts := strings.Split(v, " ")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "v1=") {
		t.Fatalf("two keys: %q", v)
	}
	for _, k := range [][]byte{keyA, keyB} {
		if err := signing.VerifyV1(k, ts, v, body, signedAt, tol); err != nil {
			t.Errorf("verify with one of the two: %v", err)
		}
	}
}

func TestVerifyV1(t *testing.T) {
	ts, v := signing.SignV1([][]byte{keyA}, signedAt, body)
	if err := signing.VerifyV1(keyA, ts, v, body, signedAt.Add(tol), tol); err != nil {
		t.Fatalf("at the tolerance: %v", err)
	}
	changed := append([]byte(nil), body...)
	for i := range changed {
		changed[i] ^= 1
		if err := signing.VerifyV1(keyA, ts, v, changed, signedAt, tol); !errors.Is(err, signing.ErrBadSignature) {
			t.Fatalf("byte %d changed: %v", i, err)
		}
		changed[i] ^= 1
	}
	for _, c := range []struct {
		name    string
		ts, sig string
		key     []byte
		now     time.Time
		want    error
	}{
		{"another key", ts, v, keyB, signedAt, signing.ErrBadSignature},
		{"past the tolerance", ts, v, keyA, signedAt.Add(tol + time.Second), signing.ErrBadTimestamp},
		{"before it", ts, v, keyA, signedAt.Add(-tol - time.Second), signing.ErrBadTimestamp},
		{"no timestamp", "", v, keyA, signedAt, signing.ErrBadTimestamp},
		{"a signed timestamp", "+" + ts, v, keyA, signedAt, signing.ErrBadTimestamp},
		{"another timestamp", strconv.FormatInt(signedAt.Unix()+1, 10), v, keyA, signedAt, signing.ErrBadSignature},
		{"another scheme", ts, strings.Replace(v, "v1=", "v0=", 1), keyA, signedAt, signing.ErrBadSignature},
		{"not hex", ts, "v1=zz", keyA, signedAt, signing.ErrBadSignature},
		{"no signature", ts, "", keyA, signedAt, signing.ErrBadSignature},
	} {
		if err := signing.VerifyV1(c.key, c.ts, c.sig, body, c.now, tol); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if err := signing.VerifyV1(keyA, ts, "v0=x "+v, body, signedAt, tol); err != nil {
		t.Errorf("a v1 value after another scheme's: %v", err)
	}
}

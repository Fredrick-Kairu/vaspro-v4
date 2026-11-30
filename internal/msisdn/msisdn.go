// Package msisdn reads Kenyan mobile numbers and finds their operator
// from v3's prefix table (ADR 0014), so v4 picks the same network v3
// does. The table is data, embedded from
// docs/reference/v3/ke-routes/ke-number-prefixes.v3.json: it is v3's, not
// the Communications Authority's numbering plan, so ported numbers are
// misdetected as in v3. When the checked plan arrives it replaces the
// file; no code changes.
package msisdn

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

//go:embed data/ke-number-prefixes.v3.json
var kePrefixes []byte

// KEPrefixTable is the embedded table's bytes.
func KEPrefixTable() []byte { return slices.Clone(kePrefixes) }

// Network is v3's network name: SAFARICOM, AIRTEL_KE, TELKOM_KE, EQUITEL.
type Network string

// Unknown is the table's fallback; a number with it is refused.
const Unknown Network = "UNKNOWN"

var (
	// ErrInvalid is not a Kenyan mobile number in any spelling v4 reads.
	ErrInvalid = errors.New("msisdn: not a valid Kenyan mobile number")
	// ErrUnknownNetwork is a valid number no rule gives an operator for.
	// v3 sent these through INFNAT; v4 refuses them.
	ErrUnknownNetwork = errors.New("msisdn: no operator for this number")
)

type rule struct {
	Prefix  string  `json:"prefix"`
	Network Network `json:"network"`
}

type table struct {
	Valid struct {
		Length        int      `json:"length"`
		AllowedStarts []string `json:"allowed_starts"`
	} `json:"valid_kenyan_msisdn"`
	Rules    []rule  `json:"rules"`
	Fallback Network `json:"fallback"`
}

var (
	keOnce  sync.Once
	keTable table
	keErr   error
)

func ke() (table, error) {
	keOnce.Do(func() { keTable, keErr = parse(kePrefixes) })
	return keTable, keErr
}

func parse(b []byte) (table, error) {
	var t table
	if err := json.Unmarshal(b, &t); err != nil {
		return t, fmt.Errorf("msisdn: the prefix table: %w", err)
	}
	if t.Valid.Length != 12 || len(t.Valid.AllowedStarts) == 0 || len(t.Rules) == 0 || t.Fallback != Unknown {
		return t, errors.New("msisdn: the prefix table is missing its length, starts, rules or UNKNOWN fallback")
	}
	for _, r := range t.Rules {
		if !digitsOnly(r.Prefix) || !strings.HasPrefix(r.Prefix, "254") || r.Network == "" || r.Network == Unknown {
			return t, fmt.Errorf("msisdn: the prefix table has a bad rule %q → %q", r.Prefix, r.Network)
		}
	}
	// Longest prefix wins, whatever order the file lists them in.
	slices.SortStableFunc(t.Rules, func(a, b rule) int { return len(b.Prefix) - len(a.Prefix) })
	return t, nil
}

// LookupKE reads a Kenyan mobile number, as 254…, +254…, 0… or the nine
// digits alone, and returns it as 12 digits with its operator.
func LookupKE(raw string) (string, Network, error) {
	t, err := ke()
	if err != nil {
		return "", "", err
	}
	n, ok := normalise(raw)
	if !ok || len(n) != t.Valid.Length || !slices.ContainsFunc(t.Valid.AllowedStarts, func(s string) bool { return strings.HasPrefix(n, s) }) {
		return "", "", ErrInvalid
	}
	for _, r := range t.Rules {
		if strings.HasPrefix(n, r.Prefix) {
			return n, r.Network, nil
		}
	}
	return "", "", ErrUnknownNetwork
}

// KENetworks is every network the table can give, sorted.
func KENetworks() ([]Network, error) {
	t, err := ke()
	if err != nil {
		return nil, err
	}
	var out []Network
	for _, r := range t.Rules {
		if !slices.Contains(out, r.Network) {
			out = append(out, r.Network)
		}
	}
	slices.Sort(out)
	return out, nil
}

// normalise turns the spellings v3 accepted into 254 and nine digits:
// "+254…", "254…", "0" and nine digits, or nine digits alone.
func normalise(raw string) (string, bool) {
	s := strings.TrimPrefix(raw, "+")
	if !digitsOnly(s) {
		return "", false
	}
	switch {
	case strings.HasPrefix(raw, "+"):
		return s, strings.HasPrefix(s, "254")
	case len(s) == 12 && strings.HasPrefix(s, "254"):
		return s, true
	case len(s) == 10 && s[0] == '0':
		return "254" + s[1:], true
	case len(s) == 9 && s[0] != '0':
		return "254" + s, true
	}
	return "", false
}

func digitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

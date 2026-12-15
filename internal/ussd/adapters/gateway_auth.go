package adapters

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
)

// HeaderGatewayToken carries a gateway's shared secret, for a gateway
// that can send headers; one that can't puts it in the route's path.
const HeaderGatewayToken = "X-Vaspro-Gateway-Token" //nolint:gosec // G101: a header's name, not a secret

// HeaderClientIP is the caller's address as VASPRO's gateway service saw
// it; that service strips any the caller sent (task 4.4). Duplicated from
// payments' and messaging's api packages.
const HeaderClientIP = "X-Vaspro-Client-Ip"

// minGatewaySecret is a secret's shortest length, in bytes.
const minGatewaySecret = 32

// GatewayAuthConfig is how one gateway is authenticated (OQ-60's answer
// pending): up to two shared secrets (two while rotating), CIDRs, or both.
type GatewayAuthConfig struct {
	Secrets []string
	CIDRs   []netip.Prefix
}

// GatewayAuth checks a gateway's request: every check configured must
// pass.
type GatewayAuth struct {
	secrets [][sha256.Size]byte
	cidrs   []netip.Prefix
}

// NewGatewayAuth refuses a gateway with neither a secret nor CIDRs, so
// its route is never open.
func NewGatewayAuth(gateway string, c GatewayAuthConfig) (*GatewayAuth, error) {
	if len(c.Secrets) == 0 && len(c.CIDRs) == 0 {
		return nil, fmt.Errorf("ussd: gateway %s has neither a secret nor CIDRs", gateway)
	}
	if len(c.Secrets) > 2 {
		return nil, fmt.Errorf("ussd: gateway %s has %d secrets; at most two (the current and the next)", gateway, len(c.Secrets))
	}
	a := &GatewayAuth{cidrs: c.CIDRs}
	for _, s := range c.Secrets {
		if len(s) < minGatewaySecret {
			return nil, fmt.Errorf("ussd: gateway %s has a secret under %d bytes", gateway, minGatewaySecret)
		}
		a.secrets = append(a.secrets, sha256.Sum256([]byte(s)))
	}
	for _, p := range c.CIDRs {
		if !p.IsValid() {
			return nil, errors.New("ussd: gateway " + gateway + " has an invalid CIDR")
		}
	}
	return a, nil
}

// Allow checks r: a secret given in the path or the header (each one
// given must match), and the caller's IP from HeaderClientIP, never
// RemoteAddr (the gateway service's own address).
func (a *GatewayAuth) Allow(r *http.Request, pathToken string) bool {
	if len(a.secrets) > 0 {
		given := 0
		for _, t := range []string{pathToken, r.Header.Get(HeaderGatewayToken)} {
			if t == "" {
				continue
			}
			given++
			if !a.secretMatches(t) {
				return false
			}
		}
		if given == 0 {
			return false
		}
	}
	if len(a.cidrs) > 0 {
		ip, err := netip.ParseAddr(r.Header.Get(HeaderClientIP))
		if err != nil {
			return false
		}
		in := false
		for _, p := range a.cidrs {
			in = in || p.Contains(ip.Unmap())
		}
		if !in {
			return false
		}
	}
	return true
}

// secretMatches compares t with every secret in constant time, by their
// hashes, so neither its length nor which secret matched shows.
func (a *GatewayAuth) secretMatches(t string) bool {
	h := sha256.Sum256([]byte(t))
	match := 0
	for _, s := range a.secrets {
		match |= subtle.ConstantTimeCompare(h[:], s[:])
	}
	return match == 1
}

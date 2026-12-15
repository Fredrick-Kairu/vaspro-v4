// Package egress is how VASPRO calls URLs its clients give it (webhook
// endpoints, USSD apps' URLs): the URL checked before it's stored, and a
// client that refuses, at the moment of connecting, any address that
// isn't public. Moved from webhooks (task 11.5).
package egress

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// MaxURLLength is the longest URL a client may give.
const MaxURLLength = 2048

// refusedPrefixes are the ranges no call may reach, beyond what
// netip.Addr's own predicates cover.
var refusedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, and broadcast
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
}

// nat64 is the well-known NAT64 prefix: its last 32 bits are an IPv4
// address the NAT64 gateway connects to.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// AddressAllowed reports whether VASPRO may connect to addr: not
// unspecified, loopback, private (RFC 1918, unique-local), link-local
// (cloud metadata's 169.254.169.254 included), multicast, or a reserved
// range. An IPv4-mapped IPv6 address, and a NAT64 one, are judged as the
// IPv4 address they carry.
func AddressAllowed(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.Is6() && nat64.Contains(addr.WithZone("")) {
		b := addr.As16()
		return AddressAllowed(netip.AddrFrom4([4]byte(b[12:16])))
	}
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return false
	}
	for _, p := range refusedPrefixes {
		if p.Contains(addr.WithZone("")) {
			return false
		}
	}
	return true
}

// ErrURLNotAllowed: not a URL VASPRO will call.
var ErrURLNotAllowed = errors.New("egress: URL not allowed")

// URLError is CheckURL's refusal and its reason, for the caller's own
// error text.
type URLError struct{ Reason string }

func (e *URLError) Error() string { return ErrURLNotAllowed.Error() + ": " + e.Reason }

// Unwrap makes a URLError ErrURLNotAllowed.
func (e *URLError) Unwrap() error { return ErrURLNotAllowed }

func refuse(reason string) error { return &URLError{Reason: reason} }

// CheckURL checks a URL before it's stored: https (http only when
// allowInsecure, for development), a host, no user information or
// fragment, at most MaxURLLength characters, and, for a literal address,
// one AddressAllowed accepts. A name is checked again at every
// connection, after DNS (NewClient).
func CheckURL(raw string, allowInsecure bool) error {
	if len(raw) > MaxURLLength || strings.ContainsAny(raw, " \t\r\n") {
		return refuse(fmt.Sprintf("longer than %d characters or contains whitespace", MaxURLLength))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return refuse("not a URL")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowInsecure:
	default:
		return refuse("https only")
	}
	if u.User != nil {
		return refuse("no user name or password in the URL")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return refuse("no fragment")
	}
	host := u.Hostname()
	if host == "" {
		return refuse("no host")
	}
	if addr, err := netip.ParseAddr(host); err == nil && !allowInsecure && !AddressAllowed(addr) {
		return refuse("not a public address")
	}
	return nil
}

// ErrAddressRefused: a dialled address AddressAllowed rejects.
var ErrAddressRefused = errors.New("address not allowed")

// Config configures a client.
type Config struct {
	// AllowInsecure allows private addresses, for development and tests
	// only.
	AllowInsecure bool
	// Timeout limits each request, the answer's body included; none when
	// zero (the caller's context then decides).
	Timeout time.Duration
	// RootCAs are the trusted roots; the system's when nil.
	RootCAs *x509.CertPool
	// MaxIdleConnsPerHost; 4 when zero.
	MaxIdleConnsPerHost int
}

// NewClient is an HTTP client that never uses a proxy, never follows a
// redirect, and refuses, at the moment of connecting, any address
// AddressAllowed rejects: the check runs on the address actually
// dialled, after DNS, so a name that resolves (or later re-resolves)
// inward is refused too. Its errors wrap ErrAddressRefused for such an
// address.
func NewClient(cfg Config) *http.Client {
	if cfg.MaxIdleConnsPerHost <= 0 {
		cfg.MaxIdleConnsPerHost = 4
	}
	dialer := &net.Dialer{Timeout: cfg.Timeout}
	if !cfg.AllowInsecure {
		dialer.Control = refusePrivate
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{RootCAs: cfg.RootCAs, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   cfg.Timeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
			ResponseHeaderTimeout: cfg.Timeout,
		},
		Timeout: cfg.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// refusePrivate is the dialer's last check before connecting.
func refusePrivate(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !AddressAllowed(ap.Addr()) {
		return fmt.Errorf("%w: %s", ErrAddressRefused, address)
	}
	return nil
}

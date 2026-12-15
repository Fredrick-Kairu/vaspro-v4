package egress_test

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
)

// Moved from webhooks/domain (task 11.5), with the IPv4-mapped and NAT64
// forms added.
func TestAddressAllowed(t *testing.T) {
	cases := map[string]bool{
		"203.0.113.10":    true,
		"8.8.8.8":         true,
		"2001:4860::8888": true,
		"0.1.2.3":         false,
		"127.0.0.1":       false,
		"::1":             false,
		"::":              false,
		"10.0.0.1":        false,
		"172.31.255.255":  false,
		"192.168.0.1":     false,
		"169.254.0.1":     false,
		"169.254.169.254": false,
		"fe80::1":         false,
		"100.64.0.1":      false,
		"100.127.0.1":     false,
		"192.0.0.8":       false,
		"198.18.0.1":      false,
		"240.0.0.1":       false,
		"255.255.255.255": false,
		"239.1.1.1":       false,
		"ff02::1":         false,
		"fc00::1":         false,
		"fd00:ec2::254":   false,
		"::ffff:8.8.8.8":  true,
		// IPv4-mapped IPv6: each judged as its IPv4 address.
		"::ffff:127.0.0.1":       false,
		"::ffff:10.0.0.1":        false,
		"::ffff:172.16.0.1":      false,
		"::ffff:192.168.1.1":     false,
		"::ffff:169.254.169.254": false,
		"::ffff:100.64.0.1":      false,
		"::ffff:0.0.0.0":         false,
		// NAT64: the local-use /48 always; the well-known /96 as the IPv4
		// address it carries.
		"64:ff9b:1::1":             false,
		"64:ff9b::7f00:1":          false, // 127.0.0.1
		"64:ff9b::a00:1":           false, // 10.0.0.1
		"64:ff9b::a9fe:a9fe":       false, // 169.254.169.254
		"64:ff9b::6440:1":          false, // 100.64.0.1
		"64:ff9b::808:808":         true,  // 8.8.8.8
		"2001:db8::1":              false,
		"fe80::1%eth0":             false,
		"::ffff:7f00:1":            false, // the mapped loopback, written in hex
		"0:0:0:0:0:ffff:a9fe:a9fe": false,
	}
	for addr, want := range cases {
		if got := egress.AddressAllowed(netip.MustParseAddr(addr)); got != want {
			t.Errorf("AddressAllowed(%s) = %v, want %v", addr, got, want)
		}
	}
	if egress.AddressAllowed(netip.Addr{}) {
		t.Error("the zero address is allowed")
	}
}

// Moved from webhooks/domain (task 11.5).
func TestCheckURL(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", 2049-len("https://example.com/"))
	cases := []struct {
		name     string
		url      string
		insecure bool
		ok       bool
	}{
		{"a public https URL is allowed", "https://hooks.example.com/vaspro?x=1", false, true},
		{"a port is allowed", "https://hooks.example.com:8443/in", false, true},
		{"a public literal address is allowed", "https://203.0.113.10/in", false, true},
		{"exactly 2,048 characters is allowed", long[:2048], false, true},
		{"plain http is refused", "http://hooks.example.com/in", false, false},
		{"plain http is allowed in development", "http://hooks.example.com/in", true, true},
		{"other schemes are refused", "ftp://hooks.example.com/in", true, false},
		{"user information is refused", "https://user:pass@hooks.example.com/in", false, false},
		{"a user name alone is refused", "https://user@hooks.example.com/in", false, false},
		{"a fragment is refused", "https://hooks.example.com/in#frag", false, false},
		{"no host is refused", "https:///in", false, false},
		{"a relative URL is refused", "/in", false, false},
		{"garbage is refused", "::not a url", false, false},
		{"whitespace is refused", "https://hooks.example.com/a b", false, false},
		{"2,049 characters is refused", long, false, false},
		{"loopback is refused", "https://127.0.0.1/in", false, false},
		{"another loopback address is refused", "https://127.8.9.10/in", false, false},
		{"IPv6 loopback is refused", "https://[::1]/in", false, false},
		{"10/8 is refused", "https://10.1.2.3/in", false, false},
		{"172.16/12 is refused", "https://172.20.0.1/in", false, false},
		{"192.168/16 is refused", "https://192.168.1.1/in", false, false},
		{"cloud metadata is refused", "https://169.254.169.254/latest/meta-data", false, false},
		{"CGNAT is refused", "https://100.64.0.1/in", false, false},
		{"IPv6 unique-local metadata is refused", "https://[fd00:ec2::254]/in", false, false},
		{"IPv6 link-local is refused", "https://[fe80::1]/in", false, false},
		{"IPv4-mapped loopback is refused", "https://[::ffff:127.0.0.1]/in", false, false},
		{"IPv4-mapped metadata is refused", "https://[::ffff:169.254.169.254]/in", false, false},
		{"NAT64 loopback is refused", "https://[64:ff9b::7f00:1]/in", false, false},
		{"multicast is refused", "https://224.0.0.1/in", false, false},
		{"the unspecified address is refused", "https://0.0.0.0/in", false, false},
		{"a private address is allowed in development", "http://127.0.0.1:8080/in", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := egress.CheckURL(c.url, c.insecure)
			if c.ok && err != nil {
				t.Fatalf("CheckURL(%q) = %v, want allowed", c.url, err)
			}
			var ue *egress.URLError
			if !c.ok && (!errors.Is(err, egress.ErrURLNotAllowed) || !errors.As(err, &ue) || ue.Reason == "") {
				t.Fatalf("CheckURL(%q) = %v, want ErrURLNotAllowed with a reason", c.url, err)
			}
		})
	}
}

func get(c *http.Client, url string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// TestNewClient_RefusesPrivateAddressesUnlessInsecure: the address is
// checked when dialling, after DNS, so a name that resolves inward is
// refused too.
func TestNewClient_RefusesPrivateAddressesUnlessInsecure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	secure := egress.NewClient(egress.Config{RootCAs: roots})
	for name, url := range map[string]string{
		"a literal loopback address":       srv.URL,
		"localhost, resolving to loopback": "https://localhost" + port + "/in",
	} {
		if err := get(secure, url); !errors.Is(err, egress.ErrAddressRefused) {
			t.Errorf("%s: %v, want ErrAddressRefused", name, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the server was reached %d times, want never", n)
	}
	insecure := egress.NewClient(egress.Config{RootCAs: roots, AllowInsecure: true})
	if err := get(insecure, srv.URL); err != nil || hits.Load() != 1 {
		t.Fatalf("with the development setting: %v, %d hits", err, hits.Load())
	}
}

func TestNewClient_NeverFollowsRedirectsOrProxies(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { followed.Add(1) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)

	c := egress.NewClient(egress.Config{AllowInsecure: true})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || followed.Load() != 0 || proxied.Load() != 0 {
		t.Fatalf("status %d, followed %d, proxied %d; want the redirect itself, never followed or proxied",
			resp.StatusCode, followed.Load(), proxied.Load())
	}
}

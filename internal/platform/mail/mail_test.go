package mail_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/mail"
)

// fakeSMTP is just enough of an SMTP server for these tests: EHLO,
// STARTTLS, AUTH PLAIN, MAIL, RCPT, DATA and QUIT, over plain TCP or
// implicit TLS, with a self-signed certificate for 127.0.0.1.
type fakeSMTP struct {
	t        *testing.T
	ln       net.Listener
	tlsCfg   *tls.Config
	roots    *x509.CertPool
	startTLS bool   // offer STARTTLS on a plain connection
	implicit bool   // TLS from the first byte
	user     string // offer AUTH PLAIN (once encrypted) and expect this login
	pass     string
	silent   bool // accept the connection and never answer

	mu   sync.Mutex
	got  []received
	auth []string // the usernames that authenticated
}

type received struct {
	from string
	to   []string
	data string
	tls  bool
}

func newFakeSMTP(t *testing.T, configure func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	cert, roots := selfSigned(t)
	f := &fakeSMTP{t: t, tlsCfg: &tls.Config{Certificates: []tls.Certificate{cert}}, roots: roots}
	if configure != nil {
		configure(f)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if f.implicit {
		ln = tls.NewListener(ln, f.tlsCfg)
	}
	f.ln = ln
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

func (f *fakeSMTP) addr() string { return f.ln.Addr().String() }

func (f *fakeSMTP) clientTLS() *tls.Config { return &tls.Config{RootCAs: f.roots} }

func (f *fakeSMTP) received() []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]received(nil), f.got...)
}

func (f *fakeSMTP) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeSMTP) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if f.silent {
		_, _ = conn.Read(make([]byte, 1)) // hold it open until the client gives up
		return
	}
	encrypted := f.implicit
	authed := false
	r := bufio.NewReader(conn)
	w := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	var cur received
	w("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO", "HELO":
			lines := []string{"fake"}
			if f.startTLS && !encrypted {
				lines = append(lines, "STARTTLS")
			}
			if f.user != "" && encrypted {
				lines = append(lines, "AUTH PLAIN")
			}
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				w("250" + sep + l)
			}
		case "STARTTLS":
			w("220 go ahead")
			tc := tls.Server(conn, f.tlsCfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			conn, r, encrypted = tc, bufio.NewReader(tc), true
		case "AUTH":
			parts := strings.Fields(line)
			if len(parts) != 3 || !strings.EqualFold(parts[1], "PLAIN") {
				w("504 unsupported")
				continue
			}
			raw, _ := base64.StdEncoding.DecodeString(parts[2])
			creds := strings.Split(string(raw), "\x00")
			if len(creds) == 3 && creds[1] == f.user && creds[2] == f.pass {
				authed = true
				f.mu.Lock()
				f.auth = append(f.auth, creds[1])
				f.mu.Unlock()
				w("235 ok")
			} else {
				w("535 authentication failed")
			}
		case "MAIL":
			if f.user != "" && !authed {
				w("530 authentication required")
				continue
			}
			cur = received{from: between(line, "<", ">"), tls: encrypted}
			w("250 ok")
		case "RCPT":
			cur.to = append(cur.to, between(line, "<", ">"))
			w("250 ok")
		case "DATA":
			w("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			cur.data = b.String()
			f.mu.Lock()
			f.got = append(f.got, cur)
			f.mu.Unlock()
			w("250 queued")
		case "QUIT":
			w("221 bye")
			return
		default:
			w("250 ok")
		}
	}
}

func between(s, open, close string) string {
	i := strings.Index(s, open)
	j := strings.LastIndex(s, close)
	if i < 0 || j <= i {
		return ""
	}
	return s[i+1 : j]
}

func selfSigned(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake smtp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true,

		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

const msg = "From: no-reply@vaspro.example\r\nTo: user@vaspro.example\r\nSubject: hi\r\n\r\nhello\r\n"

func send(t *testing.T, cfg mail.Config) error {
	t.Helper()
	s, err := mail.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s.Send(context.Background(), "no-reply@vaspro.example", []string{"user@vaspro.example"}, []byte(msg))
}

func TestSend_Plain(t *testing.T) {
	f := newFakeSMTP(t, nil)
	if err := send(t, mail.Config{Addr: f.addr()}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := f.received()
	if len(got) != 1 {
		t.Fatalf("server received %d messages, want 1", len(got))
	}
	if got[0].from != "no-reply@vaspro.example" || len(got[0].to) != 1 || got[0].to[0] != "user@vaspro.example" {
		t.Errorf("envelope = %q -> %q", got[0].from, got[0].to)
	}
	if !strings.Contains(got[0].data, "Subject: hi") || !strings.Contains(got[0].data, "hello") {
		t.Errorf("data = %q", got[0].data)
	}
}

func TestSend_StartTLSWithLogin(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS, f.user, f.pass = true, "smtp-user", "smtp-pass" })
	err := send(t, mail.Config{Addr: f.addr(), TLS: mail.TLSStartTLS, Username: "smtp-user", Password: "smtp-pass", TLSConfig: f.clientTLS()})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := f.received()
	if len(got) != 1 || !got[0].tls {
		t.Fatalf("want one message over TLS, got %+v", got)
	}
	if len(f.auth) != 1 || f.auth[0] != "smtp-user" {
		t.Errorf("authenticated as %q, want smtp-user", f.auth)
	}
}

func TestSend_ImplicitTLSWithLogin(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.implicit, f.user, f.pass = true, "smtp-user", "smtp-pass" })
	err := send(t, mail.Config{Addr: f.addr(), TLS: mail.TLSImplicit, Username: "smtp-user", Password: "smtp-pass", TLSConfig: f.clientTLS()})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := f.received(); len(got) != 1 || !got[0].tls {
		t.Fatalf("want one message over TLS, got %+v", got)
	}
}

func TestSend_WrongPassword(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.implicit, f.user, f.pass = true, "smtp-user", "smtp-pass" })
	err := send(t, mail.Config{Addr: f.addr(), TLS: mail.TLSImplicit, Username: "smtp-user", Password: "wrong", TLSConfig: f.clientTLS()})
	if err == nil {
		t.Fatal("Send succeeded with a wrong password")
	}
	if len(f.received()) != 0 {
		t.Error("a message was accepted without a login")
	}
}

// A relay that doesn't offer STARTTLS must not get the login in clear:
// the send fails rather than carrying on unencrypted.
func TestSend_StartTLSNotOffered(t *testing.T) {
	f := newFakeSMTP(t, nil)
	err := send(t, mail.Config{Addr: f.addr(), TLS: mail.TLSStartTLS, Username: "smtp-user", Password: "smtp-pass", TLSConfig: f.clientTLS()})
	if err == nil {
		t.Fatal("Send succeeded without STARTTLS")
	}
	if len(f.received()) != 0 {
		t.Error("a message was sent unencrypted")
	}
}

// The relay's certificate is checked: one this client doesn't trust fails.
func TestSend_UntrustedCertificate(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.implicit = true })
	if err := send(t, mail.Config{Addr: f.addr(), TLS: mail.TLSImplicit}); err == nil {
		t.Fatal("Send trusted a self-signed certificate")
	}
}

func TestSend_Timeout(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.silent = true })
	start := time.Now()
	err := send(t, mail.Config{Addr: f.addr(), Timeout: 200 * time.Millisecond})
	if err == nil {
		t.Fatal("Send succeeded against a server that never answers")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Send took %v; the timeout was 200ms", d)
	}
}

func TestNew_Refuses(t *testing.T) {
	cases := map[string]mail.Config{
		"no port":               {Addr: "localhost"},
		"unknown TLS mode":      {Addr: "localhost:25", TLS: "ssl"},
		"login without TLS":     {Addr: "smtp.example:25", Username: "u", Password: "p"},
		"username, no password": {Addr: "smtp.example:465", TLS: mail.TLSImplicit, Username: "u"},
		"password, no username": {Addr: "smtp.example:465", TLS: mail.TLSImplicit, Password: "p"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := mail.New(cfg)
			if !errors.Is(err, mail.ErrConfig) {
				t.Fatalf("New(%+v) = %v, want ErrConfig", cfg, err)
			}
		})
	}
}

func TestParseTLSMode(t *testing.T) {
	for in, want := range map[string]mail.TLSMode{"": mail.TLSNone, "none": mail.TLSNone, "starttls": mail.TLSStartTLS, "implicit": mail.TLSImplicit} {
		got, err := mail.ParseTLSMode(in)
		if err != nil || got != want {
			t.Errorf("ParseTLSMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := mail.ParseTLSMode("ssl"); !errors.Is(err, mail.ErrConfig) {
		t.Errorf("ParseTLSMode(ssl) = %v, want ErrConfig", err)
	}
}

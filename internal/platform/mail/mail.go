// Package mail sends email over SMTP for every service that emails:
// plain to Mailpit in local development, or STARTTLS or implicit TLS
// with a login to a real relay (Amazon SES and the like). A login is
// never sent unencrypted, and the relay's certificate is always
// checked.
package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"time"
)

// TLSMode is how a connection to the relay is encrypted.
type TLSMode string

const (
	// TLSNone is plain SMTP: Mailpit locally. A login is refused.
	TLSNone TLSMode = "none"
	// TLSStartTLS upgrades a plain connection (port 587); a relay that
	// doesn't offer STARTTLS fails the send.
	TLSStartTLS TLSMode = "starttls"
	// TLSImplicit is TLS from the first byte (port 465).
	TLSImplicit TLSMode = "implicit"
)

// DefaultTimeout bounds one send, from dialling to QUIT.
const DefaultTimeout = 30 * time.Second

// ErrConfig is a Config New refuses.
var ErrConfig = errors.New("mail: invalid config")

// ParseTLSMode reads a <SVC>_SMTP_TLS value; "" is TLSNone.
func ParseTLSMode(s string) (TLSMode, error) {
	switch m := TLSMode(s); m {
	case "":
		return TLSNone, nil
	case TLSNone, TLSStartTLS, TLSImplicit:
		return m, nil
	default:
		return "", fmt.Errorf("%w: TLS mode %q (want none, starttls or implicit)", ErrConfig, s)
	}
}

// Config is one relay.
type Config struct {
	Addr     string // host:port
	Username string // both or neither of Username and Password
	Password string
	TLS      TLSMode       // "" is TLSNone
	Timeout  time.Duration // 0 is DefaultTimeout
	// TLSConfig overrides the client's TLS settings (tests' roots); nil
	// uses the system's roots. ServerName defaults to Addr's host.
	TLSConfig *tls.Config
}

// Sender sends through one relay, dialling it for every message.
type Sender struct {
	cfg  Config
	host string
}

// New checks cfg and returns its Sender.
func New(cfg Config) (*Sender, error) {
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("%w: address %q: %v", ErrConfig, cfg.Addr, err)
	}
	if cfg.TLS, err = ParseTLSMode(string(cfg.TLS)); err != nil {
		return nil, err
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return nil, fmt.Errorf("%w: give both a username and a password, or neither", ErrConfig)
	}
	if cfg.Username != "" && cfg.TLS == TLSNone {
		return nil, fmt.Errorf("%w: a login needs TLS (starttls or implicit); it would cross the network in clear", ErrConfig)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Sender{cfg: cfg, host: host}, nil
}

// Send sends msg (headers and body, CRLF line endings) from from to
// every address in to.
func (s *Sender) Send(ctx context.Context, from string, to []string, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	conn, err := s.dial(ctx)
	if err != nil {
		return err
	}
	// Every read and write stops at the deadline, or when ctx ends.
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("mail: greeting from %s: %w", s.cfg.Addr, err)
	}
	defer func() { _ = c.Close() }()

	if s.cfg.TLS == TLSStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("mail: %s doesn't offer STARTTLS", s.cfg.Addr)
		}
		if err := c.StartTLS(s.tlsConfig()); err != nil {
			return fmt.Errorf("mail: STARTTLS with %s: %w", s.cfg.Addr, err)
		}
	}
	if s.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.host)); err != nil {
			return fmt.Errorf("mail: login to %s: %w", s.cfg.Addr, err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mail: MAIL FROM: %w", err)
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return fmt.Errorf("mail: RCPT TO: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mail: DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("mail: writing the message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mail: ending the message: %w", err)
	}
	return c.Quit()
}

func (s *Sender) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("mail: dialling %s: %w", s.cfg.Addr, err)
	}
	if s.cfg.TLS != TLSImplicit {
		return conn, nil
	}
	tc := tls.Client(conn, s.tlsConfig())
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mail: TLS with %s: %w", s.cfg.Addr, err)
	}
	return tc, nil
}

func (s *Sender) tlsConfig() *tls.Config {
	cfg := &tls.Config{}
	if s.cfg.TLSConfig != nil {
		cfg = s.cfg.TLSConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = s.host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

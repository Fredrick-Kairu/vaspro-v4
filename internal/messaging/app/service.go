// Package app holds messaging's use cases (data model §11).
package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/uploads"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/routing"
)

var (
	// ErrNotFound is an account the caller can't work in, or a message or
	// limit it doesn't have (VAL-4003).
	ErrNotFound = errors.New("app: not found")
	// ErrPermissionDenied is a member whose role doesn't allow it
	// (AUTH-4024).
	ErrPermissionDenied = errors.New("app: the role doesn't allow this")
	// ErrStepUpRequired is a limit change without a fresh step-up
	// (AUTH-4012).
	ErrStepUpRequired = errors.New("app: a fresh step-up is required")
	// ErrValidation is a malformed request (VAL-4000).
	ErrValidation = errors.New("app: validation failed")
)

// Refused is a message the checks turned down, with its catalogue code:
// for a single send, the answer; in a batch, a stored rejected message.
type Refused struct {
	Code   problem.Code
	Detail string
}

func (r *Refused) Error() string { return string(r.Code) + ": " + r.Detail }

func refuse(code problem.Code, format string, args ...any) *Refused {
	return &Refused{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Permissions a dashboard user needs (accounts' catalogue, task 7.2).
const (
	PermRead   = "messaging:read"
	PermSend   = "messaging:send"
	PermManage = "messaging:manage"
)

// Caller is who's asking: a dashboard user (User, Session) or an API
// client (Client, its account ClientTenant and its Environment), as the
// gateway forwarded them.
type Caller struct {
	User         uuid.UUID
	Session      uuid.UUID
	Client       uuid.UUID
	ClientTenant uuid.UUID
	Environment  string
	// ExplorerUser is the dashboard user behind an API explorer call
	// (task 8.3): the client is the account's sandbox one.
	ExplorerUser uuid.UUID
}

// IsClient reports an API client.
func (c Caller) IsClient() bool { return c.Client != uuid.Nil }

// Environments: a sandbox credential's messages go to the simulator and
// only to the reserved numbers (task 7.13); everything else is live.
const (
	EnvLive    = string(environment.Live)
	EnvSandbox = string(environment.Sandbox)
)

// Env is the environment the caller's messages are in: a sandbox API
// client's are sandbox; a dashboard user's and a live client's are live.
func (c Caller) Env() string {
	if c.IsClient() && c.Environment == EnvSandbox {
		return EnvSandbox
	}
	return EnvLive
}

// sees reports whether the caller may see something in env: an API client
// sees only its own environment's; a dashboard user sees both.
func (c Caller) sees(env string) bool { return !c.IsClient() || c.Env() == env }

// LimitCounter counts sends against limits (adapters.LimitStore).
type LimitCounter interface {
	Apply(ctx context.Context, counters []domain.Counter) (adapters.Applied, error)
	Release(ctx context.Context, counters []domain.Counter) error
	// Current reads the counters' values (task 7.11's headroom).
	Current(ctx context.Context, counters []domain.Counter) ([]int64, error)
}

// Deps is what the service is built from.
type Deps struct {
	Pool     *vasdb.Pool
	Clock    clock.Clock
	Access   adapters.Access
	Accounts adapters.Accounts
	Contacts adapters.Contacts
	Ledger   adapters.Ledger
	Identity adapters.Identity
	Limits   LimitCounter
	// Packs by country code; only countries with an sms block can send.
	Packs  map[string]*packs.Pack
	Routes routing.Table
	// HashKey keys recipient_hash (HMAC-SHA256), 32 bytes.
	HashKey []byte
	Logger  *slog.Logger
	// Reports configures delivery-report intake (task 7.9).
	Reports ReportConfig
	// Campaigns configures campaigns' runner (task 7.11); zero values
	// take DefaultCampaignConfig's.
	Campaigns CampaignConfig
	// Uploads stores campaigns' recipient files; nil turns uploads off
	// (VAL-4000).
	Uploads *uploads.Uploads
	// Sandboxes are the countries' reserved test numbers, by country code
	// (packs/<cc>/sandbox.yaml): a country with none can't take sandbox
	// sends (task 7.13).
	Sandboxes map[string]*packs.Sandbox
}

// Service is messaging's use cases.
type Service struct {
	Deps
	// engineDown: the last hand-off pass couldn't reach the broker, so
	// the alert has been logged.
	engineDown atomic.Bool
}

// New builds the service.
func New(d Deps) (*Service, error) {
	if len(d.HashKey) != 32 {
		return nil, errors.New("app: the recipient hash key must be 32 bytes")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	def := DefaultCampaignConfig()
	for _, f := range []struct {
		v *int
		d int
	}{
		{&d.Campaigns.MaxPace, def.MaxPace}, {&d.Campaigns.DefaultPace, def.DefaultPace}, {&d.Campaigns.PageSize, def.PageSize},
		{&d.Campaigns.Runners, def.Runners}, {&d.Campaigns.Claim, def.Claim},
	} {
		if *f.v == 0 {
			*f.v = f.d
		}
	}
	if d.Campaigns.InlineWait == 0 {
		d.Campaigns.InlineWait = def.InlineWait
	}
	c := d.Campaigns
	if c.MaxPace > 6000 || c.DefaultPace < 1 || c.DefaultPace > c.MaxPace || c.PageSize < 1 || c.PageSize > 1000 || c.Runners < 1 || c.Claim < 1 {
		return nil, fmt.Errorf("app: campaign settings out of range: %+v", c)
	}
	return &Service{Deps: d}, nil
}

// authorize lets a dashboard user with the permission, or an API client
// (live or sandbox) in its own account, act on tenant; the gateway has
// checked the client's scopes.
func (s *Service) authorize(ctx context.Context, c Caller, tenant uuid.UUID, perm string) error {
	if c.IsClient() {
		if c.ClientTenant != tenant || (c.Environment != EnvLive && c.Environment != EnvSandbox) {
			return ErrNotFound
		}
		return nil
	}
	if c.User == uuid.Nil {
		return ErrNotFound
	}
	err := s.Access.CheckAccess(ctx, c.User, tenant, perm)
	switch {
	case errors.Is(err, adapters.ErrNoTenantAccess):
		return ErrNotFound
	case errors.Is(err, adapters.ErrPermissionDenied):
		return ErrPermissionDenied
	case err != nil:
		return fmt.Errorf("app: checking access: %w", err)
	}
	return nil
}

// recipientHash keys what was sent to, so a message can be found by
// number after its number is redacted (data model §11).
func (s *Service) recipientHash(number string) []byte {
	m := hmac.New(sha256.New, s.HashKey)
	m.Write([]byte(strings.TrimSpace(number)))
	return m.Sum(nil)
}

// smsPack is the country's pack, if it can send SMS.
func (s *Service) smsPack(country string) (*packs.Pack, error) {
	p, ok := s.Packs[country]
	if !ok || p.SMS == nil {
		return nil, refuse(problem.KYC4020, "SMS isn't available in %s yet", country)
	}
	return p, nil
}

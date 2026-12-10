// Package app holds applications' use cases (data model §13): drafting,
// submitting and withdrawing applications for sender IDs, shortcodes and
// USSD codes, each network moved by the state machine in domain/.
package app

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Permissions (accounts' catalogue, task 10.2a).
const (
	PermRead   = "applications:read"
	PermManage = "applications:manage"
)

// Environments: a sandbox application runs through every step on its own
// and never reaches staff, billing or an operator (data model §13).
const (
	EnvLive    = string(environment.Live)
	EnvSandbox = string(environment.Sandbox)
)

var (
	// ErrNotFound: no such application, or the caller may not see it, or
	// may not work in the account at all, alike.
	ErrNotFound = errors.New("app: not found")
	// ErrPermissionDenied: the caller is in the account but its role
	// doesn't allow this.
	ErrPermissionDenied = errors.New("app: the role doesn't allow this")
	// ErrStaffOnly: a staff route called by someone who isn't staff.
	ErrStaffOnly = errors.New("app: only VASPRO staff may do this")
	// ErrStepUpRequired: the staff member's session needs a fresh step-up.
	ErrStepUpRequired = errors.New("app: a fresh step-up is required")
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
}

// IsClient reports an API client.
func (c Caller) IsClient() bool { return c.Client != uuid.Nil }

// actorID is who the history names: the user or the API client.
func (c Caller) actorID() uuid.UUID {
	if c.IsClient() {
		return c.Client
	}
	return c.User
}

// sees reports whether the caller may see an application in env: an API
// client sees only its own environment's; a dashboard user sees both.
func (c Caller) sees(env string) bool { return !c.IsClient() || c.Environment == env }

// Deps is what the service is built from.
type Deps struct {
	Pool     *vasdb.Pool
	Clock    clock.Clock
	Packs    map[string]*packs.Pack
	Accounts adapters.Accounts
	Identity adapters.Identity
	// Billing invoices an approved network's setup fee and clears a
	// lapse's invoice (task 10.5).
	Billing adapters.Billing
	// Mailer sends the status emails (task 10.6); DashboardURL is where
	// they link to, the dashboard's base URL.
	Mailer       adapters.Mailer
	DashboardURL string
	// SandboxDelay is how long a sandbox item waits in a step before the
	// sandbox takes it (data model §13); 0 is DefaultSandboxDelay.
	SandboxDelay time.Duration
	Logger       *slog.Logger
}

// DefaultSandboxDelay is how long a sandbox item waits in each step.
const DefaultSandboxDelay = 5 * time.Second

// Service is applications' use cases.
type Service struct{ Deps }

// New builds a Service.
func New(d Deps) *Service {
	if d.SandboxDelay == 0 {
		d.SandboxDelay = DefaultSandboxDelay
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Service{Deps: d}
}

// Application is an application as its client sees it.
type Application struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	Kind        domain.Kind
	Environment string
	CountryCode string
	Currency    string
	Name        *string
	Preference  *string
	Purpose     string
	DocumentIDs []uuid.UUID
	Reference   *string // once submitted
	Status      domain.Summary
	Items       []Item // by network
	CreatedAt   time.Time
	SubmittedAt *time.Time
}

// Item is one network of an application.
type Item struct {
	ID             uuid.UUID
	Network        string
	State          domain.State
	Label          *string
	Reason         *string
	MNOReference   *string
	StateChangedAt time.Time
	// Options are the operator's options offered or chosen (not those
	// superseded or released), round by round.
	Options []Option
}

// Option is one of an operator's options for an item, with its price.
type Option struct {
	ID                uuid.UUID
	Round             int
	Code              string
	Currency          string
	SetupFeeMinor     int64
	RecurringFeeMinor int64
	Interval          string // month or year
	PricesIncludeTax  bool
	HeldUntil         *time.Time
	Status            string // offered or chosen
}

// FormView is what an application of a kind needs in the account's
// country.
type FormView struct {
	Kind              domain.Kind
	CountryCode       string
	Form              domain.Form
	PaymentWindowDays int
}

// NewApplication is a draft as asked for. Environment is a dashboard
// user's choice ("" is live); an API client's is its token's.
type NewApplication struct {
	domain.Draft
	Environment string
}

// Patch is a draft's change; a nil field is left as it is.
type Patch struct {
	Name        *string
	Preference  *string
	Purpose     *string
	DocumentIDs *[]uuid.UUID
}

// ListFilter narrows a page of applications.
type ListFilter struct {
	Kind        domain.Kind // "" for every kind
	Environment string      // "" for both (dashboard users only)
	Cursor      string
	Limit       int
}

// Page is one page of applications.
type Page struct {
	Applications []Application
	NextCursor   string // "" on the last page
}

// refuse is a refusal the client is told, with its catalogue code.
func refuse(code problem.Code, format string, args ...any) error {
	return problem.New(code, fmt.Sprintf(format, args...))
}

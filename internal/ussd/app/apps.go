package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// Permissions (accounts' catalogue, task 11.4).
const (
	PermRead   = "ussd:read"
	PermManage = "ussd:manage"
)

var (
	// ErrNotFound: no such app or version, or the caller may not see it,
	// or may not work in the account at all, alike.
	ErrNotFound = errors.New("app: not found")
	// ErrPermissionDenied: the caller is in the account but its role
	// doesn't allow this.
	ErrPermissionDenied = errors.New("app: the role doesn't allow this")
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

// Sealer seals and opens apps' signing secrets (platform/crypto's
// Envelope).
type Sealer interface {
	Opener
	Seal(ctx context.Context, keyID string, plaintext []byte) ([]byte, error)
}

// Apps is the apps API's use cases: apps of every mode, and a menu app's
// versions (draft, publish, rollback).
type Apps struct {
	Pool     *db.Pool
	Accounts adapters.Accounts
	Secrets  Sealer
	Clock    clock.Clock
	Pack     *packs.Pack
	// AllowInsecureURLs allows http and private addresses, for
	// development only.
	AllowInsecureURLs bool
	Log               *slog.Logger
	// Billing answers whether a released channel still owes, before its
	// owner reclaims it; Blocked is the codes whose running sessions end
	// at their next step (task 11.6).
	Billing adapters.Billing
	Blocked adapters.BlockedCodes
	// Grace is how long a session can outlive its code's last step: the
	// blocked set keeps a released code for the longest session timeout
	// plus it.
	Grace time.Duration
	// Ledger sets the USSD wallet's low-balance level and answers the
	// setup's status (task 11.7).
	Ledger adapters.Ledger
}

// NewApp is an app to create.
type NewApp struct {
	Environment, Name, Mode, URL, FailoverURL, DefaultMessage, UnavailableMessage string
}

// AppChanges are an app's settings to change; nil leaves one as it is,
// "" clears an optional one.
type AppChanges struct {
	Name, URL, FailoverURL, DefaultMessage, UnavailableMessage *string
}

// App is an app as its client sees it (never its secret).
type App struct {
	ID, TenantID                                                                  uuid.UUID
	Environment, Name, Mode, URL, FailoverURL, DefaultMessage, UnavailableMessage string
	// CurrentVersion is the published version sessions start on, 0 when
	// none.
	CurrentVersion       int
	CreatedAt, UpdatedAt time.Time
}

// Version is a menu version.
type Version struct {
	Number      int
	Status      string
	Nodes       json.RawMessage
	Current     bool
	CreatedAt   time.Time
	PublishedAt *time.Time
}

// Create makes an app; a menu or callback app's signing secret is
// returned once. Needs ussd:manage. An API client's app is in its own
// environment.
func (a *Apps) Create(ctx context.Context, c Caller, tenant uuid.UUID, n NewApp) (App, []byte, error) {
	env := n.Environment
	if c.IsClient() {
		if env != "" && env != c.Environment {
			return App{}, nil, ErrNotFound
		}
		env = c.Environment
	}
	if err := a.authorize(ctx, c, tenant, PermManage, env); err != nil {
		return App{}, nil, err
	}
	if env != envLive && env != envSandbox {
		return App{}, nil, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	if err := a.checkSettings(n.Mode, n.Name, n.URL, n.FailoverURL, n.DefaultMessage, n.UnavailableMessage); err != nil {
		return App{}, nil, err
	}
	id, err := ids.New()
	if err != nil {
		return App{}, nil, err
	}
	p := store.CreateAppParams{ID: id, TenantID: tenant, Environment: env, Name: n.Name, Mode: store.UssdAppMode(n.Mode),
		Url: optional(n.URL), FailoverUrl: optional(n.FailoverURL), DefaultMessage: n.DefaultMessage,
		UnavailableMessage: optional(n.UnavailableMessage), At: a.Clock.Now()}
	var secret []byte
	if n.Mode != string(store.UssdAppModeExternal) {
		if secret, p.SigningSecretSealed, err = a.newSecret(ctx); err != nil {
			return App{}, nil, err
		}
	}
	var out App
	err = a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		row, err := store.New(tx).CreateApp(ctx, p)
		if err != nil {
			return err
		}
		out = view(row, 0)
		return nil
	})
	if err != nil {
		return App{}, nil, fmt.Errorf("app: creating the app: %w", err)
	}
	return out, secret, nil
}

// Get is one app. Needs ussd:read.
func (a *Apps) Get(ctx context.Context, c Caller, tenant, id uuid.UUID) (App, error) {
	var out App
	err := a.withApp(ctx, c, tenant, id, PermRead, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		var err error
		out, err = a.viewOf(ctx, q, row)
		return err
	})
	return out, err
}

// List is the account's apps in an environment, oldest first: an API
// client's own; a dashboard user names one. Needs ussd:read.
func (a *Apps) List(ctx context.Context, c Caller, tenant uuid.UUID, env string) ([]App, error) {
	if c.IsClient() {
		if env != "" && env != c.Environment {
			return nil, ErrNotFound
		}
		env = c.Environment
	}
	if err := a.authorize(ctx, c, tenant, PermRead, env); err != nil {
		return nil, err
	}
	if env != envLive && env != envSandbox {
		return nil, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	var out []App
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rows, err := q.ListApps(ctx, env)
		if err != nil {
			return err
		}
		out = make([]App, 0, len(rows))
		for _, row := range rows {
			v, err := a.viewOf(ctx, q, row)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("app: listing apps: %w", err)
	}
	return out, nil
}

// Update changes an app's settings; its mode never changes. Needs
// ussd:manage.
func (a *Apps) Update(ctx context.Context, c Caller, tenant, id uuid.UUID, ch AppChanges) (App, error) {
	var out App
	err := a.withApp(ctx, c, tenant, id, PermManage, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		name, url, failover := pick(ch.Name, row.Name), pick(ch.URL, row.Url.String), pick(ch.FailoverURL, row.FailoverUrl.String)
		def, unavailable := pick(ch.DefaultMessage, row.DefaultMessage), pick(ch.UnavailableMessage, row.UnavailableMessage.String)
		if err := a.checkSettings(string(row.Mode), name, url, failover, def, unavailable); err != nil {
			return err
		}
		updated, err := q.UpdateApp(ctx, store.UpdateAppParams{Name: name, Url: optional(url), FailoverUrl: optional(failover),
			DefaultMessage: def, UnavailableMessage: optional(unavailable), At: a.Clock.Now(), ID: row.ID})
		if err != nil {
			return err
		}
		out, err = a.viewOf(ctx, q, updated)
		return err
	})
	return out, err
}

// RotateSecret replaces a menu or callback app's signing secret,
// returned once; the old one stops at once. Needs ussd:manage.
func (a *Apps) RotateSecret(ctx context.Context, c Caller, tenant, id uuid.UUID) ([]byte, error) {
	var secret []byte
	err := a.withApp(ctx, c, tenant, id, PermManage, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		if row.Mode == store.UssdAppModeExternal {
			return refuse(problem.VAL4000, "an external app has no signing secret: v3's format is passed through unsigned")
		}
		plain, sealed, err := a.newSecret(ctx)
		if err != nil {
			return err
		}
		if _, err := q.SetAppSecret(ctx, store.SetAppSecretParams{SigningSecretSealed: sealed, At: a.Clock.Now(), ID: row.ID}); err != nil {
			return err
		}
		secret = plain
		return nil
	})
	return secret, err
}

// Versions are a menu app's versions, newest first. Needs ussd:read.
func (a *Apps) Versions(ctx context.Context, c Caller, tenant, id uuid.UUID) ([]Version, error) {
	var out []Version
	err := a.withApp(ctx, c, tenant, id, PermRead, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		rows, err := q.ListVersions(ctx, row.ID)
		if err != nil {
			return err
		}
		out = make([]Version, 0, len(rows))
		for _, v := range rows {
			out = append(out, versionView(v, row))
		}
		return nil
	})
	return out, err
}

// Version is one of a menu app's versions by its number. Needs
// ussd:read.
func (a *Apps) Version(ctx context.Context, c Caller, tenant, id uuid.UUID, number int) (Version, error) {
	var out Version
	err := a.withApp(ctx, c, tenant, id, PermRead, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		v, err := q.GetVersionByNumber(ctx, store.GetVersionByNumberParams{AppID: row.ID, Number: int32(number)}) //nolint:gosec // a version's number is small; a larger one is simply not found
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = versionView(v, row)
		return nil
	})
	return out, err
}

// SaveDraft creates or replaces a menu app's draft: the nodes given, or
// a copy of the current version (fromCurrent). Save checks the graph
// (domain.ValidateDraft): its shape, references, URLs and every screen's
// length. Needs ussd:manage.
func (a *Apps) SaveDraft(ctx context.Context, c Caller, tenant, id uuid.UUID, nodes []byte, fromCurrent bool) (Version, error) {
	if (len(nodes) > 0) == fromCurrent {
		return Version{}, refuse(problem.VAL4000, "give the nodes or from_current, not both")
	}
	var out Version
	err := a.withApp(ctx, c, tenant, id, PermManage, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		if row.Mode != store.UssdAppModeMenu {
			return refuse(problem.VAL4037, "only a menu app has versions")
		}
		if fromCurrent {
			if !row.CurrentVersionID.Valid {
				return refuse(problem.VAL4037, "the app has no current version to start from")
			}
			cur, err := q.GetVersion(ctx, row.CurrentVersionID.Bytes)
			if err != nil {
				return err
			}
			nodes = cur.Nodes
		}
		g, err := domain.ParseGraph(nodes)
		if err != nil {
			return refuse(problem.VAL4000, "%v", err)
		}
		if err := domain.ValidateDraft(g, a.limits()); err != nil {
			return graphRefusal(problem.VAL4000, err)
		}
		canonical, err := json.Marshal(g)
		if err != nil {
			return err
		}
		var v store.UssdMenuVersion
		draft, err := q.GetDraft(ctx, row.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			vid, ierr := ids.New()
			if ierr != nil {
				return ierr
			}
			v, err = q.CreateVersion(ctx, store.CreateVersionParams{ID: vid, TenantID: tenant, AppID: row.ID, Nodes: canonical, At: a.Clock.Now()})
		case err == nil:
			v, err = q.UpdateDraft(ctx, store.UpdateDraftParams{Nodes: canonical, ID: draft.ID})
		}
		if isUniqueViolation(err) || errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4037, "the draft changed at the same time; try again")
		}
		if err != nil {
			return err
		}
		out = versionView(v, row)
		return nil
	})
	return out, err
}

// Publish freezes the draft and makes it current: new sessions start on
// it, sessions in progress keep theirs. It checks the graph again
// (domain.ValidatePublish): every node reachable, none of a kind not
// available yet (VAL-4037). Needs ussd:manage.
func (a *Apps) Publish(ctx context.Context, c Caller, tenant, id uuid.UUID) (Version, error) {
	var out Version
	err := a.withApp(ctx, c, tenant, id, PermManage, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		draft, err := q.GetDraft(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4037, "there's no draft to publish")
		}
		if err != nil {
			return err
		}
		g, err := domain.ParseGraph(draft.Nodes)
		if err != nil {
			return fmt.Errorf("app: a stored draft isn't readable: %w", err)
		}
		if err := domain.ValidatePublish(g, a.limits()); err != nil {
			if errors.Is(err, domain.ErrUnavailableNode) {
				return graphRefusal(problem.VAL4037, err)
			}
			return graphRefusal(problem.VAL4000, err)
		}
		v, err := q.PublishVersion(ctx, store.PublishVersionParams{At: a.Clock.Now(), ID: draft.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4037, "the draft was published at the same time")
		}
		if err != nil {
			return err
		}
		if row, err = q.SetCurrentVersion(ctx, store.SetCurrentVersionParams{VersionID: pgtype.UUID{Bytes: v.ID, Valid: true},
			At: a.Clock.Now(), ID: row.ID}); err != nil {
			return err
		}
		out = versionView(v, row)
		return nil
	})
	return out, err
}

// Rollback makes the published version before the current one current;
// again, the one before that. Sessions in progress keep their version.
// Needs ussd:manage.
func (a *Apps) Rollback(ctx context.Context, c Caller, tenant, id uuid.UUID) (App, error) {
	var out App
	err := a.withApp(ctx, c, tenant, id, PermManage, func(ctx context.Context, q *store.Queries, row store.UssdApp) error {
		nothing := refuse(problem.VAL4037, "there's no earlier published version to roll back to")
		if !row.CurrentVersionID.Valid {
			return nothing
		}
		cur, err := q.GetVersion(ctx, row.CurrentVersionID.Bytes)
		if err != nil {
			return err
		}
		prev, err := q.PreviousPublished(ctx, store.PreviousPublishedParams{AppID: row.ID, BeforeNumber: cur.Number})
		if errors.Is(err, pgx.ErrNoRows) {
			return nothing
		}
		if err != nil {
			return err
		}
		if row, err = q.SetCurrentVersion(ctx, store.SetCurrentVersionParams{VersionID: pgtype.UUID{Bytes: prev.ID, Valid: true},
			At: a.Clock.Now(), ID: row.ID}); err != nil {
			return err
		}
		out = view(row, int(prev.Number))
		return nil
	})
	return out, err
}

// IsClient reports an API client.
func (c Caller) IsClient() bool { return c.Client != uuid.Nil }

// authorize: an API client works in its own account and environment (env
// "" for any of its own); a dashboard user in an account whose role has
// perm, asked of accounts every time.
func (a *Apps) authorize(ctx context.Context, c Caller, tenant uuid.UUID, perm, env string) error {
	if c.IsClient() {
		if c.ClientTenant != tenant || (c.Environment != envLive && c.Environment != envSandbox) || (env != "" && env != c.Environment) {
			return ErrNotFound
		}
		return nil
	}
	if c.User == uuid.Nil {
		return ErrNotFound
	}
	err := a.Accounts.CheckTenantAccess(ctx, c.User, tenant, perm)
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

// withApp authorizes the caller, then runs fn on the app in the
// account's transaction; an app the caller may not see is ErrNotFound.
func (a *Apps) withApp(ctx context.Context, c Caller, tenant, id uuid.UUID, perm string,
	fn func(ctx context.Context, q *store.Queries, row store.UssdApp) error) error {
	if err := a.authorize(ctx, c, tenant, perm, ""); err != nil {
		return err
	}
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.GetApp(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if c.IsClient() && row.Environment != c.Environment {
			return ErrNotFound
		}
		return fn(ctx, q, row)
	})
	var p *problem.Problem
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPermissionDenied) || errors.As(err, &p) {
		return err
	}
	return fmt.Errorf("app: the app: %w", err)
}

// checkSettings is an app's settings for its mode: a name; a menu app
// with no URL; an external or callback app with a URL the egress guard
// allows and an optional failover; messages that fit a screen.
func (a *Apps) checkSettings(mode, name, url, failover, def, unavailable string) error {
	if n := utf8.RuneCountInString(name); n < 1 || n > 100 {
		return refuse(problem.VAL4000, "name is 1 to 100 characters")
	}
	switch store.UssdAppMode(mode) {
	case store.UssdAppModeMenu:
		if url != "" || failover != "" {
			return refuse(problem.VAL4000, "a menu app has no url or failover_url: a node names its own")
		}
	case store.UssdAppModeExternal, store.UssdAppModeCallback:
		if url == "" {
			return refuse(problem.VAL4000, "an %s app needs a url", mode)
		}
		for field, u := range map[string]string{"url": url, "failover_url": failover} {
			if u == "" {
				continue
			}
			var uerr *egress.URLError
			if err := egress.CheckURL(u, a.AllowInsecureURLs); errors.As(err, &uerr) {
				return refuse(problem.VAL4000, "%s: %s", field, uerr.Reason)
			}
		}
	default:
		return refuse(problem.VAL4000, "mode is menu, external or callback")
	}
	for field, m := range map[string]string{"default_message": def, "unavailable_message": unavailable} {
		if m == "" && field == "unavailable_message" {
			continue
		}
		if m == "" || utf8.RuneCountInString(m) > 200 {
			return refuse(problem.VAL4000, "%s is 1 to 200 characters", field)
		}
		if reason := domain.ScreenProblem(m, a.limits()); reason != "" {
			return refuse(problem.VAL4000, "%s: %s", field, reason)
		}
	}
	return nil
}

func (a *Apps) limits() domain.Limits {
	return domain.Limits{ScreenChars: a.Pack.USSD.ScreenChars, ScreenCharsUCS2: a.Pack.USSD.ScreenCharsUCS2,
		CheckURL: func(u string) error { return egress.CheckURL(u, a.AllowInsecureURLs) }}
}

// secretBytes is a signing secret's length.
const secretBytes = 32

func (a *Apps) newSecret(ctx context.Context) (plain, sealed []byte, err error) {
	plain = make([]byte, secretBytes)
	if _, err := rand.Read(plain); err != nil {
		return nil, nil, fmt.Errorf("app: a secret: %w", err)
	}
	if sealed, err = a.Secrets.Seal(ctx, SecretKeyID, plain); err != nil {
		return nil, nil, fmt.Errorf("app: sealing the secret: %w", err)
	}
	return plain, sealed, nil
}

// viewOf is an app with its current version's number.
func (a *Apps) viewOf(ctx context.Context, q *store.Queries, row store.UssdApp) (App, error) {
	if !row.CurrentVersionID.Valid {
		return view(row, 0), nil
	}
	v, err := q.GetVersion(ctx, row.CurrentVersionID.Bytes)
	if err != nil {
		return App{}, err
	}
	return view(row, int(v.Number)), nil
}

func view(row store.UssdApp, current int) App {
	return App{ID: row.ID, TenantID: row.TenantID, Environment: row.Environment, Name: row.Name, Mode: string(row.Mode),
		URL: row.Url.String, FailoverURL: row.FailoverUrl.String, DefaultMessage: row.DefaultMessage,
		UnavailableMessage: row.UnavailableMessage.String, CurrentVersion: current, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
}

func versionView(v store.UssdMenuVersion, app store.UssdApp) Version {
	out := Version{Number: int(v.Number), Status: v.Status, Nodes: json.RawMessage(v.Nodes), CreatedAt: v.CreatedAt,
		Current: app.CurrentVersionID.Valid && app.CurrentVersionID.Bytes == v.ID}
	if v.PublishedAt.Valid {
		t := v.PublishedAt.Time
		out.PublishedAt = &t
	}
	return out
}

// maxDetailProblems caps the graph's problems a refusal lists.
const maxDetailProblems = 10

// graphRefusal is a graph's problems as one refusal, each naming its
// node and field.
func graphRefusal(code problem.Code, err error) error {
	var ge *domain.GraphError
	if !errors.As(err, &ge) {
		return refuse(code, "%v", err)
	}
	parts := make([]string, 0, maxDetailProblems)
	for i, p := range ge.Problems {
		if i == maxDetailProblems {
			parts = append(parts, fmt.Sprintf("and %d more", len(ge.Problems)-i))
			break
		}
		where := "the menu"
		if p.Node != "" {
			where = fmt.Sprintf("node %q", p.Node)
		}
		if p.Field != "" {
			where += " " + p.Field
		}
		parts = append(parts, where+": "+p.Reason)
	}
	return refuse(code, "%s", strings.Join(parts, "; "))
}

func refuse(code problem.Code, format string, args ...any) error {
	return problem.New(code, fmt.Sprintf(format, args...))
}

func pick(changed *string, was string) string {
	if changed != nil {
		return *changed
	}
	return was
}

func optional(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

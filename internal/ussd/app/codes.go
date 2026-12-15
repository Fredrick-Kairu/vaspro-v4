package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/bus"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// The codes' events and sources (data model §14, task 11.6).
const (
	EventCodeStatusChanged = "ussd_code.status_changed"
	eventAssetActivated    = "billable_asset.activated"
	eventAssetReleased     = "billable_asset.released"
	// assetType is billing's source_type for ussd's own channels and
	// ranges; a dedicated code is Applications' (sourceApplication).
	assetType         = "ussd_code"
	sourceSelfService = "self_service"
	sourceApplication = "application_item"
	// maxPoolPage is the most a page of the pool lists.
	maxPoolPage = 1000
)

// NewCode is a channel or range to claim on one of VASPRO's parent codes.
type NewCode struct {
	Environment string
	Kind        domain.Kind
	Parent      string
	Extension   int
}

// Code is a code as its client sees it.
type Code struct {
	ID, TenantID uuid.UUID
	Environment  string
	Kind         domain.Kind
	Status       domain.CodeStatus
	Parent       string
	From, To     int
	// Dialled is the code as dialled: *309*12#, a range *309*20#-*309*29#,
	// or a dedicated code.
	Dialled     string
	Network     string
	AppID       *uuid.UUID
	Source      string
	Reason      string
	AllocatedAt time.Time
	ReleasedAt  *time.Time
}

// Claim takes a free channel or range on one of VASPRO's parent codes:
// the account's at once; live, billed monthly from today (task 11.6).
// Refused (VAL-4036): a parent VASPRO doesn't serve in the environment,
// live self-service closed or its fee not set, an extension taken or
// reserved, one cooling off for another account or, for its previous
// owner, still owing billing, and the sandbox's cap. Needs ussd:manage.
func (a *Apps) Claim(ctx context.Context, c Caller, tenant uuid.UUID, n NewCode) (Code, error) {
	env := n.Environment
	if c.IsClient() {
		if env != "" && env != c.Environment {
			return Code{}, ErrNotFound
		}
		env = c.Environment
	}
	if err := a.authorize(ctx, c, tenant, PermManage, env); err != nil {
		return Code{}, err
	}
	u := a.Pack.USSD
	span, fee, err := a.checkClaim(env, n)
	if err != nil {
		return Code{}, err
	}
	now := a.Clock.Now()
	if err := a.checkCooloff(ctx, tenant, env, n.Parent, span, now); err != nil {
		return Code{}, err
	}
	id, err := newID()
	if err != nil {
		return Code{}, err
	}
	var out Code
	err = a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockParent(ctx, store.LockParentParams{Environment: env, Parent: n.Parent}); err != nil {
			return err
		}
		if env == envSandbox {
			held, err := q.CountSharedCodes(ctx, env)
			if err != nil {
				return err
			}
			if int(held) >= u.SandboxCodesPerTenant {
				return refuse(problem.VAL4036, "a sandbox account holds at most %d channels and ranges", u.SandboxCodesPerTenant)
			}
		}
		row, err := q.CreateCode(ctx, store.CreateCodeParams{ID: id, TenantID: tenant, Environment: env,
			Kind: store.UssdCodeKind(n.Kind), Status: store.UssdCodeStatusActive, Parent: text(n.Parent),
			ExtensionFrom: int4(span.From), ExtensionTo: int4(span.To), Source: sourceSelfService, At: now})
		if isExclusionViolation(err) {
			return refuse(problem.VAL4036, "%s is taken", dialled(n.Parent, span))
		}
		if err != nil {
			return err
		}
		out = codeView(row)
		if err := a.codeEvent(ctx, tx, out, nil, ""); err != nil {
			return err
		}
		if env != envLive {
			return nil
		}
		return a.assetActivated(ctx, tx, out, fee, now)
	})
	if err != nil {
		var p *problem.Problem
		if errors.As(err, &p) {
			return Code{}, err
		}
		return Code{}, fmt.Errorf("app: claiming the code: %w", err)
	}
	return out, nil
}

// checkClaim is the pack's say on a claim: the span it takes and, live,
// its monthly fee.
func (a *Apps) checkClaim(env string, n NewCode) (domain.Span, int64, error) {
	u := a.Pack.USSD
	if env != envLive && env != envSandbox {
		return domain.Span{}, 0, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	if n.Kind != domain.KindSharedChannel && n.Kind != domain.KindExtensionRange {
		return domain.Span{}, 0, refuse(problem.VAL4000, "kind is ussd_shared_channel or ussd_extension_range")
	}
	if !slices.Contains(a.parents(env), n.Parent) {
		return domain.Span{}, 0, refuse(problem.VAL4036, "the parent code %q isn't one VASPRO offers in %s", n.Parent, env)
	}
	var fee int64
	if env == envLive {
		if !u.SelfServiceOpen {
			return domain.Span{}, 0, refuse(problem.VAL4036, "live self-service isn't open yet")
		}
		f := u.SharedChannelFeeMinor
		if n.Kind == domain.KindExtensionRange {
			f = u.ExtensionRangeFeeMinor
		}
		if f == nil {
			return domain.Span{}, 0, refuse(problem.VAL4036, "no monthly fee is set for this kind yet")
		}
		fee = *f
	}
	span, err := domain.ClaimSpan(n.Kind, n.Extension, u.RangeSize)
	if errors.Is(err, domain.ErrNotAligned) {
		return domain.Span{}, 0, refuse(problem.VAL4000, "a range starts on a multiple of %d", u.RangeSize)
	}
	if err != nil {
		return domain.Span{}, 0, err
	}
	if span.From < u.ExtensionsFrom || span.To > u.ExtensionsTo {
		return domain.Span{}, 0, refuse(problem.VAL4000, "extensions are %d to %d", u.ExtensionsFrom, u.ExtensionsTo)
	}
	return span, fee, nil
}

// checkCooloff refuses a span overlapping a release still cooling off,
// but for its previous owner; live, that owner must owe billing nothing
// on it (billing's answer, failing closed).
func (a *Apps) checkCooloff(ctx context.Context, tenant uuid.UUID, env, parent string, span domain.Span, now time.Time) error {
	cooling, err := a.coolingOff(ctx, env, parent, now)
	if err != nil {
		return err
	}
	for _, r := range cooling {
		if int(r.ExtensionTo.Int32) < span.From || span.To < int(r.ExtensionFrom.Int32) {
			continue
		}
		if !domain.ReclaimAllowed(r.TenantID, tenant, r.ReleasedAt.Time, now, a.Pack.USSD.CooloffDays) {
			return refuse(problem.VAL4036, "%s is cooling off after its release", dialled(parent, span))
		}
		if env != envLive {
			continue
		}
		_, unpaid, err := a.Billing.AssetStanding(ctx, tenant, assetType, r.ID)
		if err != nil {
			return fmt.Errorf("app: asking billing about the released code: %w", err)
		}
		if unpaid > 0 {
			return refuse(problem.VAL4036, "%s was released with %d unpaid invoices; pay them to reclaim it", dialled(parent, span), unpaid)
		}
	}
	return nil
}

func (a *Apps) coolingOff(ctx context.Context, env, parent string, now time.Time) ([]store.CoolingOffRow, error) {
	var rows []store.CoolingOffRow
	err := a.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).CoolingOff(ctx, store.CoolingOffParams{Environment: env, Parent: text(parent),
			Since: a.cooloffSince(now)})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("app: reading the cooling-off codes: %w", err)
	}
	return rows, nil
}

func (a *Apps) cooloffSince(now time.Time) time.Time {
	return now.Add(-time.Duration(a.Pack.USSD.CooloffDays) * 24 * time.Hour)
}

func (a *Apps) parents(env string) []string {
	if env == envLive {
		return a.Pack.USSD.LiveParentCodes
	}
	return a.Pack.USSD.SandboxParentCodes
}

// Codes are the account's codes in an environment that aren't released:
// an API client's own; a dashboard user names one. Needs ussd:read.
func (a *Apps) Codes(ctx context.Context, c Caller, tenant uuid.UUID, env string) ([]Code, error) {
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
	var out []Code
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListCodes(ctx, env)
		out = make([]Code, 0, len(rows))
		for _, r := range rows {
			out = append(out, codeView(r))
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("app: listing codes: %w", err)
	}
	return out, nil
}

// Code is one of the account's codes. Needs ussd:read.
func (a *Apps) Code(ctx context.Context, c Caller, tenant, id uuid.UUID) (Code, error) {
	var out Code
	err := a.withCode(ctx, c, tenant, id, PermRead, func(_ context.Context, _ pgx.Tx, row store.UssdCode) error {
		out = codeView(row)
		return nil
	})
	return out, err
}

// FreeCodes is the pool on one of VASPRO's parent codes, in order after
// an extension: free channels, or aligned ranges whose every extension
// is free; never a reserved one, nor one cooling off for another account
// (the caller's own are offered back). Needs ussd:read.
func (a *Apps) FreeCodes(ctx context.Context, c Caller, tenant uuid.UUID, env, parent string, kind domain.Kind, after, limit int) ([]domain.Span, error) {
	if c.IsClient() {
		if env != "" && env != c.Environment {
			return nil, ErrNotFound
		}
		env = c.Environment
	}
	if err := a.authorize(ctx, c, tenant, PermRead, env); err != nil {
		return nil, err
	}
	switch {
	case env != envLive && env != envSandbox:
		return nil, refuse(problem.VAL4000, "environment is live or sandbox")
	case kind != domain.KindSharedChannel && kind != domain.KindExtensionRange:
		return nil, refuse(problem.VAL4000, "kind is ussd_shared_channel or ussd_extension_range")
	case limit < 1 || limit > maxPoolPage:
		return nil, refuse(problem.VAL4000, "limit is 1 to %d", maxPoolPage)
	case !slices.Contains(a.parents(env), parent):
		return nil, refuse(problem.VAL4036, "the parent code %q isn't one VASPRO offers in %s", parent, env)
	}
	now := a.Clock.Now()
	var held []domain.Span
	err := a.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		taken, err := q.TakenExtensions(ctx, store.TakenExtensionsParams{Environment: env, Parent: text(parent)})
		if err != nil {
			return err
		}
		for _, t := range taken {
			held = append(held, domain.Span{From: int(t.ExtensionFrom.Int32), To: int(t.ExtensionTo.Int32)})
		}
		cooling, err := q.CoolingOff(ctx, store.CoolingOffParams{Environment: env, Parent: text(parent), Since: a.cooloffSince(now)})
		for _, r := range cooling {
			if !domain.ReclaimAllowed(r.TenantID, tenant, r.ReleasedAt.Time, now, a.Pack.USSD.CooloffDays) {
				held = append(held, domain.Span{From: int(r.ExtensionFrom.Int32), To: int(r.ExtensionTo.Int32)})
			}
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("app: reading the pool: %w", err)
	}
	u := a.Pack.USSD
	return domain.Pool(domain.Span{From: u.ExtensionsFrom, To: u.ExtensionsTo}, held, kind, u.RangeSize, after, limit), nil
}

// AttachApp sets the app a code's sessions reach, one of the account's
// in the code's environment, or none. Needs ussd:manage.
func (a *Apps) AttachApp(ctx context.Context, c Caller, tenant, id uuid.UUID, appID *uuid.UUID) (Code, error) {
	var out Code
	err := a.withCode(ctx, c, tenant, id, PermManage, func(ctx context.Context, tx pgx.Tx, row store.UssdCode) error {
		q := store.New(tx)
		if row.Status == store.UssdCodeStatusReleased {
			return refuse(problem.VAL4036, "the code is released")
		}
		target := pgtype.UUID{}
		if appID != nil {
			ap, err := q.GetApp(ctx, *appID)
			if errors.Is(err, pgx.ErrNoRows) {
				return refuse(problem.VAL4000, "no such app in this account")
			}
			if err != nil {
				return err
			}
			if ap.Environment != row.Environment {
				return refuse(problem.VAL4000, "the app is of another environment than the code")
			}
			target = pgtype.UUID{Bytes: ap.ID, Valid: true}
		}
		updated, err := q.SetCodeApp(ctx, store.SetCodeAppParams{AppID: target, ID: row.ID})
		if err != nil {
			return err
		}
		out = codeView(updated)
		return nil
	})
	return out, err
}

// Release gives a channel or range back (task 11.6): live, billing stops
// billing it; running sessions end at their next step; it cools off for
// the pack's days. Released again, it's answered as it is. A dedicated
// code is released through its application. Needs ussd:manage.
func (a *Apps) Release(ctx context.Context, c Caller, tenant, id uuid.UUID) (Code, error) {
	var out Code
	changed := false
	err := a.withCode(ctx, c, tenant, id, PermManage, func(ctx context.Context, tx pgx.Tx, row store.UssdCode) error {
		if row.Kind == store.UssdCodeKindUssdCode {
			return refuse(problem.VAL4036, "a dedicated code is released through its application")
		}
		if row.Status == store.UssdCodeStatusReleased {
			out = codeView(row)
			return nil
		}
		var err error
		out, err = a.setStatus(ctx, tx, row, domain.CodeReleased, "Released by the account")
		if err != nil {
			return err
		}
		changed = true
		if out.Environment != envLive {
			return nil
		}
		return a.assetReleased(ctx, tx, out)
	})
	if err != nil {
		return Code{}, err
	}
	if changed {
		a.block(ctx, out.ID, true)
	}
	return out, nil
}

// setStatus moves a code from the status it has, with the client's
// event; ErrNoRows when another change got there first.
func (a *Apps) setStatus(ctx context.Context, tx pgx.Tx, row store.UssdCode, to domain.CodeStatus, reason string) (Code, error) {
	updated, err := store.New(tx).SetCodeStatus(ctx, store.SetCodeStatusParams{ToStatus: store.UssdCodeStatus(to), Reason: text(reason),
		At: a.Clock.Now(), ID: row.ID, FromStatus: row.Status})
	if err != nil {
		return Code{}, err
	}
	out := codeView(updated)
	from := domain.CodeStatus(row.Status)
	return out, a.codeEvent(ctx, tx, out, &from, reason)
}

// withCode authorizes the caller, then runs fn on the code in the
// account's transaction; one the caller may not see is ErrNotFound.
func (a *Apps) withCode(ctx context.Context, c Caller, tenant, id uuid.UUID, perm string,
	fn func(ctx context.Context, tx pgx.Tx, row store.UssdCode) error) error {
	if err := a.authorize(ctx, c, tenant, perm, ""); err != nil {
		return err
	}
	err := a.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		row, err := store.New(tx).GetCode(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if c.IsClient() && row.Environment != c.Environment {
			return ErrNotFound
		}
		return fn(ctx, tx, row)
	})
	var p *problem.Problem
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPermissionDenied) || errors.As(err, &p) {
		return err
	}
	return fmt.Errorf("app: the code: %w", err)
}

// block adds or removes a code from the blocked set; a failure is logged
// and the reconcile puts it right.
func (a *Apps) block(ctx context.Context, id uuid.UUID, blocked bool) {
	if a.Blocked == nil {
		return
	}
	var err error
	if blocked {
		err = a.Blocked.Block(ctx, id)
	} else {
		err = a.Blocked.Unblock(ctx, id)
	}
	if err != nil {
		a.log().ErrorContext(ctx, "ussd: updating the blocked codes; the reconcile will", "code_id", id, "blocked", blocked, "error", err)
	}
}

// ReconcileBlocked rebuilds the blocked codes from the database: the
// suspended, and the released for as long as a session could still be
// running on them (task 11.6). At startup and every few minutes, so a
// missed event leaves no code wrongly serving or wrongly blocked.
func (a *Apps) ReconcileBlocked(ctx context.Context) error {
	since := a.Clock.Now().Add(-a.longestSession())
	var ids []uuid.UUID
	err := a.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		ids, err = store.New(tx).BlockedCodes(ctx, since)
		return err
	})
	if err != nil {
		return fmt.Errorf("app: reading the blocked codes: %w", err)
	}
	if err := a.Blocked.Replace(ctx, ids); err != nil {
		return fmt.Errorf("app: replacing the blocked codes: %w", err)
	}
	return nil
}

func (a *Apps) longestSession() time.Duration {
	longest := time.Duration(0)
	for _, n := range a.Pack.USSD.Networks {
		longest = max(longest, n.SessionTimeout)
	}
	return longest + a.Grace
}

// codeStatusChanged is ussd_code.status_changed's data.
type codeStatusChanged struct {
	TenantID    string  `json:"tenant_id"`
	Environment string  `json:"environment"`
	CodeID      string  `json:"code_id"`
	Kind        string  `json:"kind"`
	Code        string  `json:"code"`
	Network     *string `json:"network"`
	FromStatus  *string `json:"from_status"`
	ToStatus    string  `json:"to_status"`
	Reason      *string `json:"reason"`
	ChangedAt   string  `json:"changed_at"`
}

func (a *Apps) codeEvent(ctx context.Context, tx pgx.Tx, c Code, from *domain.CodeStatus, reason string) error {
	data := codeStatusChanged{TenantID: c.TenantID.String(), Environment: c.Environment, CodeID: c.ID.String(), Kind: string(c.Kind),
		Code: c.Dialled, ToStatus: string(c.Status), ChangedAt: a.Clock.Now().UTC().Format(time.RFC3339Nano)}
	if c.Network != "" {
		n := c.Network
		data.Network = &n
	}
	if from != nil {
		f := string(*from)
		data.FromStatus = &f
	}
	if reason != "" {
		data.Reason = &reason
	}
	return a.writeEvent(ctx, tx, c, EventCodeStatusChanged, data)
}

func (a *Apps) assetActivated(ctx context.Context, tx pgx.Tx, c Code, fee int64, now time.Time) error {
	loc, err := time.LoadLocation(a.Pack.Timezone)
	if err != nil {
		return fmt.Errorf("app: the pack's timezone: %w", err)
	}
	data := map[string]any{"tenant_id": c.TenantID, "asset_type": assetType, "source_id": c.ID, "kind": c.Kind,
		"label": c.Dialled, "country_code": a.Pack.CountryCode, "operator_code": nil, "revenue_code": "ussd",
		"currency": a.Pack.Currency.Code, "fee_minor": fee, "prices_include_tax": a.Pack.USSD.FeesIncludeTax,
		"interval": "month", "billing_starts_on": now.In(loc).Format(time.DateOnly)}
	return a.writeEvent(ctx, tx, c, eventAssetActivated, data)
}

func (a *Apps) assetReleased(ctx context.Context, tx pgx.Tx, c Code) error {
	loc, err := time.LoadLocation(a.Pack.Timezone)
	if err != nil {
		return fmt.Errorf("app: the pack's timezone: %w", err)
	}
	data := map[string]any{"tenant_id": c.TenantID, "asset_type": assetType, "source_id": c.ID,
		"released_on": a.Clock.Now().In(loc).Format(time.DateOnly)}
	return a.writeEvent(ctx, tx, c, eventAssetReleased, data)
}

func (a *Apps) writeEvent(ctx context.Context, tx pgx.Tx, c Code, eventType string, data any) error {
	id, err := newID()
	if err != nil {
		return err
	}
	env, err := events.New(id, eventType, 1, c.TenantID, a.Clock.Now(), "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, tx, "ussd_code", c.ID, env)
}

// applicationChanged is what ussd reads of application.status_changed.
type applicationChanged struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	Environment string    `json:"environment"`
	ItemID      uuid.UUID `json:"item_id"`
	Kind        string    `json:"kind"`
	Network     string    `json:"network"`
	Label       *string   `json:"label"`
	ToState     string    `json:"to_state"`
}

// HandleApplicationEvent applies Applications' status changes to
// dedicated USSD codes (task 11.6): active registers the code on its
// network (its label read as dialled) or lifts its suspension;
// suspended suspends it; an ending releases it. A label that can't be
// read, or a code already someone's on that network, is dead-lettered
// at error level, never guessed nor overwritten. Other kinds are
// Applications' business only.
func (a *Apps) HandleApplicationEvent(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		a.log().WarnContext(ctx, "ussd: dropping an unreadable application event")
		return nil
	}
	if env.Type != "application.status_changed" {
		return nil
	}
	var ev applicationChanged
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID != env.TenantID || ev.ItemID == uuid.Nil {
		a.log().WarnContext(ctx, "ussd: dropping an application event that doesn't read", "event_id", env.ID)
		return nil
	}
	if ev.Kind != string(domain.KindDedicated) {
		return nil
	}
	existing, err := a.codeBySource(ctx, sourceApplication, ev.ItemID.String())
	if err != nil {
		return err
	}
	switch ev.ToState {
	case "active":
		if existing != nil {
			return a.applyStatus(ctx, env.ID, *existing, domain.CodeActive, "Reactivated by its application")
		}
		return a.registerDedicated(ctx, env.ID, ev)
	case "suspended":
		if existing == nil {
			return nil
		}
		return a.applyStatus(ctx, env.ID, *existing, domain.CodeSuspended, "Suspended by its application")
	case "expired", "lapsed", "withdrawn", "rejected":
		if existing == nil {
			return nil
		}
		return a.applyStatus(ctx, env.ID, *existing, domain.CodeReleased, "Its application "+ev.ToState)
	}
	return nil
}

func (a *Apps) registerDedicated(ctx context.Context, eventID uuid.UUID, ev applicationChanged) error {
	label := ""
	if ev.Label != nil {
		label = *ev.Label
	}
	code, ok := domain.NormaliseCode(label)
	if !ok {
		a.log().ErrorContext(ctx, "ussd: an active USSD application's code can't be read; correct its option and resend",
			"tenant_id", ev.TenantID, "item_id", ev.ItemID, "label", label)
		return fmt.Errorf("%w: the application item %s's label isn't a USSD code", bus.ErrDeadLetter, ev.ItemID)
	}
	id, err := newID()
	if err != nil {
		return err
	}
	err = a.Pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if already, err := inbox.MarkProcessed(ctx, tx, eventID); err != nil || already {
			return err
		}
		row, err := store.New(tx).CreateCode(ctx, store.CreateCodeParams{ID: id, TenantID: ev.TenantID, Environment: ev.Environment,
			Kind: store.UssdCodeKindUssdCode, Status: store.UssdCodeStatusActive, Code: text(code), Network: text(ev.Network),
			Source: sourceApplication, SourceRef: text(ev.ItemID.String()), At: a.Clock.Now()})
		if err != nil {
			return err
		}
		return a.codeEvent(ctx, tx, codeView(row), nil, "")
	})
	if isUniqueViolation(err) {
		a.log().ErrorContext(ctx, "ussd: an active USSD application's code is already registered on its network; never overwritten",
			"tenant_id", ev.TenantID, "item_id", ev.ItemID, "code", code, "network", ev.Network)
		return fmt.Errorf("%w: %s is already registered on %s", bus.ErrDeadLetter, code, ev.Network)
	}
	if err != nil {
		return fmt.Errorf("app: registering a dedicated code: %w", err)
	}
	return nil
}

// billingAsset is what ussd reads of billing's asset events.
type billingAsset struct {
	TenantID   uuid.UUID `json:"tenant_id"`
	SourceType string    `json:"source_type"`
	SourceID   uuid.UUID `json:"source_id"`
}

// HandleBillingEvent applies billing's asset.suspended, asset.reactivated
// and asset.released to the code they name: ussd's own channel or range,
// or Applications' item for a dedicated code (task 11.6). Running
// sessions on a suspended or released code end at their next step. A
// release by billing isn't told back to billing.
func (a *Apps) HandleBillingEvent(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		a.log().WarnContext(ctx, "ussd: dropping an unreadable billing event")
		return nil
	}
	to := map[string]domain.CodeStatus{"asset.suspended": domain.CodeSuspended, "asset.reactivated": domain.CodeActive,
		"asset.released": domain.CodeReleased}[env.Type]
	if to == "" {
		return nil
	}
	var ev billingAsset
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID != env.TenantID {
		a.log().WarnContext(ctx, "ussd: dropping a billing event that doesn't read", "event_id", env.ID)
		return nil
	}
	var row *store.UssdCode
	var err error
	switch ev.SourceType {
	case assetType:
		row, err = a.codeByID(ctx, ev.SourceID)
	case sourceApplication:
		row, err = a.codeBySource(ctx, sourceApplication, ev.SourceID.String())
	default:
		return nil // another service's asset
	}
	if err != nil {
		return err
	}
	if row == nil || row.TenantID != ev.TenantID {
		a.log().WarnContext(ctx, "ussd: a billing event for a code ussd doesn't have", "event_id", env.ID, "source_id", ev.SourceID)
		return nil
	}
	reasons := map[domain.CodeStatus]string{domain.CodeSuspended: "Suspended by billing: an unpaid invoice",
		domain.CodeActive: "Reactivated by billing: paid", domain.CodeReleased: "Released by billing"}
	return a.applyStatus(ctx, env.ID, *row, to, reasons[to])
}

// applyStatus moves a code once per event: an event already applied, or
// a code already there, changes nothing. The blocked set follows.
func (a *Apps) applyStatus(ctx context.Context, eventID uuid.UUID, row store.UssdCode, to domain.CodeStatus, reason string) error {
	moved := false
	err := a.Pool.WithTenantTx(ctx, row.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if already, err := inbox.MarkProcessed(ctx, tx, eventID); err != nil || already {
			return err
		}
		q := store.New(tx)
		cur, err := q.GetCode(ctx, row.ID)
		if err != nil {
			return err
		}
		if domain.CodeStatus(cur.Status) == to || cur.Status == store.UssdCodeStatusReleased {
			return nil
		}
		if _, err := a.setStatus(ctx, tx, cur, to, reason); err != nil {
			return err
		}
		moved = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("app: a code's status: %w", err)
	}
	if moved {
		a.block(ctx, row.ID, to != domain.CodeActive)
	}
	return nil
}

func (a *Apps) codeByID(ctx context.Context, id uuid.UUID) (*store.UssdCode, error) {
	return a.findCode(ctx, func(q *store.Queries) (store.UssdCode, error) { return q.GetCodeAsSystem(ctx, id) })
}

func (a *Apps) codeBySource(ctx context.Context, source, ref string) (*store.UssdCode, error) {
	return a.findCode(ctx, func(q *store.Queries) (store.UssdCode, error) {
		return q.FindCodeBySource(ctx, store.FindCodeBySourceParams{Source: source, SourceRef: text(ref)})
	})
}

func (a *Apps) findCode(ctx context.Context, find func(q *store.Queries) (store.UssdCode, error)) (*store.UssdCode, error) {
	var out *store.UssdCode
	err := a.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		row, err := find(store.New(tx))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &row
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("app: finding the code: %w", err)
	}
	return out, nil
}

func codeView(r store.UssdCode) Code {
	c := Code{ID: r.ID, TenantID: r.TenantID, Environment: r.Environment, Kind: domain.Kind(r.Kind), Status: domain.CodeStatus(r.Status),
		Parent: r.Parent.String, From: int(r.ExtensionFrom.Int32), To: int(r.ExtensionTo.Int32), Network: r.Network.String,
		Source: r.Source, Reason: r.Reason.String, AllocatedAt: r.AllocatedAt}
	if r.Code.Valid {
		c.Dialled = r.Code.String
	} else {
		c.Dialled = dialled(c.Parent, domain.Span{From: c.From, To: c.To})
	}
	if r.AppID.Valid {
		id := uuid.UUID(r.AppID.Bytes)
		c.AppID = &id
	}
	if r.ReleasedAt.Valid {
		t := r.ReleasedAt.Time
		c.ReleasedAt = &t
	}
	return c
}

// Dialled is a channel on parent as dialled, or a range as its first and
// last: *309*12#, *309*20#-*309*29#.
func Dialled(parent string, s domain.Span) string { return dialled(parent, s) }

// dialled is a channel as dialled, or a range as its first and last.
func dialled(parent string, s domain.Span) string {
	one := func(ext int) string { return "*" + parent + "*" + strconv.Itoa(ext) + "#" }
	if s.From == s.To {
		return one(s.From)
	}
	return one(s.From) + "-" + one(s.To)
}

func int4(n int) pgtype.Int4 { return pgtype.Int4{Int32: int32(n), Valid: true} } //nolint:gosec // extensions are 1 to 9999

func isExclusionViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23P01"
}

func newID() (uuid.UUID, error) { return ids.New() }

func (a *Apps) log() *slog.Logger {
	if a.Log == nil {
		return slog.Default()
	}
	return a.Log
}

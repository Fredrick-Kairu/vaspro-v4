package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// SimulatorGateway is the handset simulator's gateway name (task 11.8).
const SimulatorGateway = adapters.SimulatorName

// defaultSimNumber is the simulator's number when none is given: the
// first reserved test number.
const defaultSimNumber = "+254700000001"

// Simulator is the handset simulator (task 11.8, data model §14): it
// drives the same step engine as the gateway. Every session is a sandbox
// session, never charged. A sandbox app runs for real; a live menu app is
// previewed: no URL is called and nothing is recorded.
type Simulator struct {
	Service *Service
	Apps    *Apps
	Limits  adapters.SimLimits
	// Sandbox is the country's reserved test numbers.
	Sandbox *packs.Sandbox
}

// SimStart is a simulator session to start: a sandbox code to dial, or
// an app to open; for a menu app its published version or its draft.
type SimStart struct {
	Code        string
	AppID       *uuid.UUID
	Version     string // published (the default) or draft
	PhoneNumber string
	Network     string
}

// SimScreen is what the handset shows after a step.
type SimScreen struct {
	SessionID   uuid.UUID
	Screen      string
	Continue    bool
	Version     *string // "draft" or "published vN" for a menu app
	Preview     bool
	EndedReason *string
	// Choices are a preview's api_call's branches, while it waits on one.
	Choices []domain.PreviewChoice
}

// Start dials the code, or opens the app, and answers the first screen.
func (m *Simulator) Start(ctx context.Context, c Caller, tenant uuid.UUID, in SimStart) (SimScreen, error) {
	pack := m.Service.Pack.USSD
	if err := m.caller(ctx, c, tenant); err != nil {
		return SimScreen{}, err
	}
	switch {
	case (in.Code == "") == (in.AppID == nil):
		return SimScreen{}, refuse(problem.VAL4000, "give a code to dial or an app to open, not both")
	case in.Version != "" && in.Version != "published" && in.Version != "draft":
		return SimScreen{}, refuse(problem.VAL4000, "version is published or draft")
	}
	number := in.PhoneNumber
	if number == "" {
		number = defaultSimNumber
	}
	if _, ok := m.Sandbox.Lookup(number); !ok {
		return SimScreen{}, refuse(problem.VAL4029, "the simulator dials from the country's reserved test numbers only")
	}
	network := in.Network
	if network == "" {
		network = firstNetwork(pack)
	}
	if _, ok := pack.Network(network); !ok {
		return SimScreen{}, refuse(problem.VAL4000, "%q isn't one of the country's USSD networks", network)
	}

	code, ap, err := m.resolve(ctx, c, tenant, in)
	if err != nil {
		return SimScreen{}, err
	}
	sim := simStart{simulator: true}
	if ap != nil && ap.Environment == envLive { // a preview: a dashboard user's, of a menu app
		if ap.Mode != store.UssdAppModeMenu {
			return SimScreen{}, refuse(problem.VAL4000, "only a menu app is previewed: another app's URL is never called from the simulator")
		}
		sim.preview = true
	}
	if ap != nil && in.Version == "draft" {
		if sim.draft, err = m.draft(ctx, tenant, ap.ID); err != nil {
			return SimScreen{}, err
		}
	}
	if err := m.take(ctx, tenant, true); err != nil {
		return SimScreen{}, err
	}

	id, err := ids.New()
	if err != nil {
		return SimScreen{}, err
	}
	dialled := in.Code
	if dialled == "" {
		dialled = "*" + pack.SandboxParentCodes[0] + "#" // opened by its app: the sandbox's own code
	}
	msisdn := number[1:]
	req, body := adapters.SimulatorRequest(pack, id.String(), dialled, msisdn, network, "")
	st := Step{Gateway: adapters.NewSimulatorGateway(pack), Request: req, Body: body, ContentType: "application/x-www-form-urlencoded"}
	if code == nil && ap == nil {
		return SimScreen{SessionID: id, Screen: m.Service.Pack.USSD.UnavailableMessage, EndedReason: reason(domain.ReasonUnavailable)}, nil
	}
	if _, err := m.Service.begin(ctx, st, tenant, envSandbox, code, ap, sim); err != nil {
		return SimScreen{}, err
	}
	return m.screen(ctx, id)
}

// Input sends what the user typed and answers the next screen.
func (m *Simulator) Input(ctx context.Context, c Caller, tenant, id uuid.UUID, input string) (SimScreen, error) {
	ls, err := m.session(ctx, c, tenant, id)
	if err != nil {
		return SimScreen{}, err
	}
	if err := m.take(ctx, tenant, false); err != nil {
		return SimScreen{}, err
	}
	text := input
	if ls.GatewayText != "" {
		text = ls.GatewayText + "*" + input
	}
	req, body := adapters.SimulatorRequest(m.Service.Pack.USSD, id.String(), ls.Code, ls.MSISDN, ls.Network, text)
	st := Step{Gateway: adapters.NewSimulatorGateway(m.Service.Pack.USSD), Request: req, Body: body, ContentType: "application/x-www-form-urlencoded"}
	if _, err := m.Service.Handle(ctx, st); err != nil {
		return SimScreen{}, err
	}
	return m.screen(ctx, id)
}

// Cancel ends the session as the user's cancel would.
func (m *Simulator) Cancel(ctx context.Context, c Caller, tenant, id uuid.UUID) (SimScreen, error) {
	ls, err := m.session(ctx, c, tenant, id)
	if err != nil {
		return SimScreen{}, err
	}
	req, body := adapters.SimulatorRequest(m.Service.Pack.USSD, id.String(), ls.Code, ls.MSISDN, ls.Network, ls.GatewayText)
	req.Ended, req.EndEvent = true, domain.EventUserCancel
	st := Step{Gateway: adapters.NewSimulatorGateway(m.Service.Pack.USSD), Request: req, Body: body, ContentType: "application/x-www-form-urlencoded"}
	if _, err := m.Service.Handle(ctx, st); err != nil {
		return SimScreen{}, err
	}
	return m.screen(ctx, id)
}

// caller may run the simulator: ussd:manage in the account; a live API
// client never (AUTH-4016).
func (m *Simulator) caller(ctx context.Context, c Caller, tenant uuid.UUID) error {
	if c.IsClient() && c.Environment == envLive {
		return refuse(problem.AUTH4016, "the simulator is the sandbox's: use a sandbox API client")
	}
	return m.Apps.authorize(ctx, c, tenant, PermManage, "")
}

// session is the tenant's simulator session, for a caller who may use
// it: another account's, or a preview for an API client, isn't found.
func (m *Simulator) session(ctx context.Context, c Caller, tenant, id uuid.UUID) (adapters.LiveSession, error) {
	if err := m.caller(ctx, c, tenant); err != nil {
		return adapters.LiveSession{}, err
	}
	ls, err := m.Service.Sessions.Get(ctx, SimulatorGateway, id.String())
	if errors.Is(err, adapters.ErrNoSession) {
		return ls, ErrNotFound
	}
	if err != nil {
		return ls, err
	}
	if ls.TenantID != tenant || (c.IsClient() && ls.Preview) {
		return adapters.LiveSession{}, ErrNotFound
	}
	return ls, nil
}

// resolve finds the sandbox code dialled (a code that isn't the
// account's sandbox one is nil: unavailable, as a handset would hear), or
// the app named, which the caller must be able to see.
func (m *Simulator) resolve(ctx context.Context, c Caller, tenant uuid.UUID, in SimStart) (*store.UssdCode, *store.UssdApp, error) {
	var code *store.UssdCode
	var ap *store.UssdApp
	err := m.Service.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if in.AppID != nil {
			a, err := q.GetApp(ctx, *in.AppID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && c.IsClient() && a.Environment != c.Environment) {
				return ErrNotFound
			}
			ap = &a
			return err
		}
		parent, ext, ok := domain.SplitShared(in.Code)
		if !ok || !contains(m.Service.Pack.USSD.SandboxParentCodes, parent) {
			return nil
		}
		row, err := q.FindSharedCode(ctx, store.FindSharedCodeParams{Environment: envSandbox, Parent: text(parent), Extension: ext})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		code = &row
		if !row.AppID.Valid {
			return nil
		}
		a, err := q.GetApp(ctx, row.AppID.Bytes)
		if err != nil {
			return err
		}
		if a.Environment == envSandbox { // never another environment's URLs
			ap = &a
		}
		return nil
	})
	return code, ap, err
}

// draft is the app's draft graph, as it is now.
func (m *Simulator) draft(ctx context.Context, tenant, appID uuid.UUID) ([]byte, error) {
	var nodes []byte
	err := m.Service.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		v, err := store.New(tx).GetDraft(ctx, appID)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4000, "the app has no draft")
		}
		nodes = v.Nodes
		return err
	})
	return nodes, err
}

// take counts a step against the account's minute, and a start against
// its day too (task 11.8); either over its limit refuses it. Without
// Redis nothing is counted, so it refuses (fail closed).
func (m *Simulator) take(ctx context.Context, tenant uuid.UUID, start bool) error {
	pack, now := m.Service.Pack.USSD, m.Service.Clock.Now()
	ok, wait, err := m.Limits.Step(ctx, tenant, now, pack.SandboxStepsPerMinute)
	if err != nil {
		return err
	}
	if !ok {
		p := problem.New(problem.RATE4290, fmt.Sprintf("at most %d simulator steps a minute; retry after the time given in Retry-After", pack.SandboxStepsPerMinute))
		p.RetryAfter = wait
		return p
	}
	if !start {
		return nil
	}
	loc, err := time.LoadLocation(m.Service.Pack.Timezone)
	if err != nil {
		return err
	}
	if ok, err = m.Limits.Session(ctx, tenant, now.In(loc).Format(time.DateOnly), pack.SandboxSessionsPerDay); err != nil {
		return err
	}
	if !ok {
		return refuse(problem.LIM4507, "at most %d simulator sessions a day", pack.SandboxSessionsPerDay)
	}
	return nil
}

// screen is the handset after a step, read back from the session.
func (m *Simulator) screen(ctx context.Context, id uuid.UUID) (SimScreen, error) {
	ls, err := m.Service.Sessions.Get(ctx, SimulatorGateway, id.String())
	if err != nil {
		return SimScreen{}, err
	}
	out := SimScreen{SessionID: id, Screen: ls.LastReply, Continue: ls.LastContinue, Preview: ls.Preview}
	switch {
	case ls.Draft != nil:
		v := "draft"
		out.Version = &v
	case ls.VersionID != nil:
		v := "published v" + strconv.Itoa(ls.Version)
		out.Version = &v
	}
	if ls.Engine.State == domain.StateEnded {
		out.EndedReason = reason(ls.Engine.Reason)
		return out, nil
	}
	if ls.Preview && ls.Node != "" {
		g, err := m.Service.graphOf(ctx, ls)
		if err != nil {
			return SimScreen{}, err
		}
		if n := g.Nodes[ls.Node]; n.Kind == domain.NodeAPICall {
			out.Choices = domain.PreviewChoices(n)
		}
	}
	return out, nil
}

func reason(r domain.Reason) *string {
	s := string(r)
	return &s
}

// firstNetwork is the country's first USSD network in name order.
func firstNetwork(u *packs.USSD) string {
	names := make([]string, 0, len(u.Networks))
	for n := range u.Networks {
		names = append(names, n)
	}
	slices.Sort(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

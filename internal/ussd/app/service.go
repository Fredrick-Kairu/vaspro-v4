// Package app holds ussd's use cases: a gateway's step answered within
// the network's budget (task 11.5), and the sweep that ends and records
// sessions (data model §14).
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/gsm7"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// SystemRole reads across tenants: the code dialled, its app.
const SystemRole = "ussd_system"

// SecretKeyID is the KMS key sealing callback apps' signing secrets.
const SecretKeyID = "ussd-app-signing-secrets" //nolint:gosec // G101: the KMS key's name, not a key

// The environments. The gateway's route serves live codes; the
// sandbox's sessions come from the simulator (task 11.8).
const (
	envLive    = "live"
	envSandbox = "sandbox"
)

// Opener opens a sealed secret (platform/crypto's Envelope).
type Opener interface {
	Open(ctx context.Context, keyID string, blob []byte) ([]byte, error)
}

// Service answers gateways' steps.
type Service struct {
	Pool     *db.Pool
	Sessions adapters.Sessions
	Apps     adapters.AppCaller
	Charger  Charger
	Secrets  Opener
	Clock    clock.Clock
	// Pack is the country the gateways serve.
	Pack    *packs.Pack
	Metrics Metrics
	// NumberKey keys the hash of the number in events.
	NumberKey []byte
	// Grace keeps a session in Redis past its timeout, so the sweep ends
	// and records it, and an ended one until it's recorded.
	Grace time.Duration
	Log   *slog.Logger

	// Blocked is the codes whose running sessions end at their next step
	// (task 11.6); nil serves every step.
	Blocked adapters.BlockedCodes

	// versions caches published menu versions by ID (pinned).
	versions sync.Map
}

// Step is one request from a gateway: parsed, and its body as sent (an
// external app gets it unchanged).
type Step struct {
	Gateway     adapters.Gateway
	Request     adapters.GatewayRequest
	Body        []byte
	ContentType string
}

// Result is what the gateway is sent: an answer to a step, or an
// acknowledgement of an end notice.
type Result struct {
	Ack    bool
	Answer adapters.Answer
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// Handle answers one step. Its errors are v4's own (the gateway gets a
// 5xx); anything about the session is an answer. ErrMalformed (from the
// gateway's Input) is the request's fault.
func (s *Service) Handle(ctx context.Context, st Step) (Result, error) {
	req := st.Request
	ls, err := s.Sessions.Get(ctx, st.Gateway.Name(), req.SessionID)
	switch {
	case req.Ended && errors.Is(err, adapters.ErrNoSession):
		return Result{Ack: true}, nil
	case req.Ended && err == nil:
		return Result{Ack: true}, s.endNotice(ctx, ls, req)
	case errors.Is(err, adapters.ErrNoSession):
		return s.start(ctx, st)
	case err != nil:
		return Result{}, err
	}
	return s.next(ctx, st, ls)
}

// start begins a session: the code and its app, the hold, then the app.
func (s *Service) start(ctx context.Context, st Step) (Result, error) {
	req := st.Request
	code, ap, err := s.lookup(ctx, req.Code, req.Network)
	if err != nil {
		return Result{}, err
	}
	if req.Network == "" {
		s.Metrics.UnknownNetwork(st.Gateway.Name(), req.GatewayNetwork)
		s.log().Error("ussd: a network the pack doesn't map", "gateway", st.Gateway.Name(), "network_code", req.GatewayNetwork)
		return endWith(s.unavailableMessage(snapshot(ap))), nil
	}
	if code == nil {
		if s.coolingOff(ctx, req.Code) {
			return endWith(s.Pack.USSD.ReleasedMessage), nil
		}
		return endWith(s.Pack.USSD.UnavailableMessage), nil
	}
	return s.begin(ctx, st, code.TenantID, code.Environment, code, ap, simStart{})
}

// simStart is how the simulator starts a session (task 11.8): a preview
// of a live menu, a draft's graph to run; the zero value is the gateway's.
type simStart struct {
	simulator bool
	preview   bool
	draft     []byte
}

// begin creates the session for its code (nil for one the simulator
// opened by its app) and app, then opens it: the hold, then the app.
func (s *Service) begin(ctx context.Context, st Step, tenant uuid.UUID, env string, code *store.UssdCode, ap *store.UssdApp, sim simStart) (Result, error) {
	req, now := st.Request, s.Clock.Now()
	net, _ := s.Pack.USSD.Network(req.Network)
	id, err := ids.New()
	if err != nil {
		return Result{}, err
	}
	ls := adapters.LiveSession{
		ID: id, Gateway: st.Gateway.Name(), GatewaySessionID: req.SessionID, TenantID: tenant,
		Environment: env, Code: req.Code, Network: req.Network, MSISDN: req.MSISDN,
		Engine: domain.Session{State: domain.StateStarted, LastStepAt: now}, Inputs: map[string]string{},
		StartedAt: now, GatewayText: req.Text, App: snapshot(ap), Simulator: sim.simulator, Preview: sim.preview,
	}
	if code != nil {
		ls.CodeID = code.ID
	}
	if ap != nil {
		ls.AppID = &ap.ID
		ls.Engine.HasFailover = ap.FailoverUrl.Valid
	}
	if sim.draft != nil {
		ls.Draft = sim.draft
	} else if err := s.pinVersion(ctx, &ls, ap); err != nil {
		return Result{}, err
	}
	stored, created, err := s.Sessions.Create(ctx, ls, net.SessionTimeout+s.Grace, now.Add(net.SessionTimeout))
	if err != nil {
		return Result{}, err
	}
	if !created {
		return answered(stored), nil
	}
	ls.Rev = stored.Rev
	ev, err := s.opening(ctx, &ls, code, ap)
	if err != nil {
		return Result{}, err
	}
	var reply domain.Reply
	if ls.Engine, reply, err = domain.Step(ls.Engine, ev); err != nil {
		return Result{}, err
	}
	if ls.Engine.State == domain.StateEnded {
		return s.conclude(ctx, ls, reply, adapters.Answer{}, net)
	}
	return s.ask(ctx, st, ls, net)
}

// opening is the session's first event: the code can't serve it, or the
// hold's outcome.
func (s *Service) opening(ctx context.Context, ls *adapters.LiveSession, code *store.UssdCode, ap *store.UssdApp) (domain.Event, error) {
	switch {
	case code != nil && code.Status != store.UssdCodeStatusActive, ap == nil:
		return domain.EventUnavailable, nil
	case ap.Mode == store.UssdAppModeMenu && ls.VersionID == nil && ls.Draft == nil: // nothing published
		return domain.EventUnavailable, nil
	}
	if ls.Environment != envLive {
		return domain.EventHeld, nil // the sandbox is never charged (task 11.7)
	}
	tokens, err := s.Charger.Hold(ctx, *ls)
	switch {
	case errors.Is(err, ErrNoFunds):
		return domain.EventNoFunds, nil
	case errors.Is(err, ErrChargingNotEnabled):
		return domain.EventChargingOff, nil
	case errors.Is(err, ErrChargingFailed):
		return domain.EventChargingFailed, nil
	case err != nil:
		return "", fmt.Errorf("ussd: placing the hold: %w", err)
	}
	ls.Held, ls.HoldRef, ls.HoldTokens = true, "ussd_session:"+ls.ID.String(), tokens.String()
	return domain.EventHeld, nil
}

// next answers a step of a session in progress.
func (s *Service) next(ctx context.Context, st Step, ls adapters.LiveSession) (Result, error) {
	if ls.Engine.State == domain.StateEnded {
		return answered(ls), nil
	}
	input, repeat, err := st.Gateway.Input(ls.GatewayText, st.Request.Text)
	if err != nil {
		return Result{}, err
	}
	if repeat {
		return answered(ls), nil
	}
	net, _ := s.Pack.USSD.Network(ls.Network)
	var reply domain.Reply
	if s.codeBlocked(ctx, ls) { // suspended or released meanwhile (task 11.6)
		if ls.Engine, reply, err = domain.Step(ls.Engine, domain.EventUnavailable); err != nil {
			return answered(ls), nil
		}
		ls.GatewayText = st.Request.Text
		return s.conclude(ctx, ls, reply, adapters.Answer{}, net)
	}
	if domain.Expired(ls.Engine, s.Clock.Now(), net.SessionTimeout) {
		if ls.Engine, reply, err = domain.Step(ls.Engine, domain.EventTimeout); err != nil {
			return Result{}, err
		}
		return s.conclude(ctx, ls, reply, adapters.Answer{}, net)
	}
	if ls.Engine, _, err = domain.Step(ls.Engine, domain.EventUserInput); err != nil {
		return answered(ls), nil // in flight elsewhere: the stored answer
	}
	ls.Entered = append(ls.Entered, input)
	ls.GatewayText = st.Request.Text
	return s.ask(ctx, st, ls, net)
}

// ask answers the step: a menu app's runs its pinned version; otherwise
// (or once a forward node has handed the session on) it calls the URL,
// then its failover, each within its share of the budget
// (domain.Deadlines), then concludes the step.
func (s *Service) ask(ctx context.Context, st Step, ls adapters.LiveSession, net packs.USSDNetwork) (Result, error) {
	ls.GatewayText = st.Request.Text
	if ls.App.Mode == string(store.UssdAppModeMenu) && ls.Forward == nil {
		return s.menuStep(ctx, st, ls, net)
	}
	primary, failover := ls.App.URL, ls.App.FailoverURL
	if ls.Forward != nil {
		primary, failover = ls.Forward.URL, ls.Forward.FailoverURL
	}
	start := s.Clock.Now()
	primaryAt, failoverAt := domain.Deadlines(start, net.ResponseBudget, s.Pack.USSD.BudgetMargin, ls.Engine.HasFailover)
	ans, err := s.call(ctx, st, ls, primary, primaryAt.Sub(start))
	var reply domain.Reply
	if err != nil {
		s.log().Warn("ussd: the app's URL failed", "tenant_id", ls.TenantID, "app_id", ls.App.ID, "error", err)
		if ls.Engine, reply, err = domain.Step(ls.Engine, domain.EventAppMissed); err != nil {
			return Result{}, err
		}
		if ls.Engine.State == domain.StateAwaitingFailover {
			if ans, err = s.call(ctx, st, ls, failover, failoverAt.Sub(primaryAt)); err != nil {
				s.log().Warn("ussd: the app's failover URL failed", "tenant_id", ls.TenantID, "app_id", ls.App.ID, "error", err)
				if ls.Engine, reply, err = domain.Step(ls.Engine, domain.EventAppMissed); err != nil {
					return Result{}, err
				}
				return s.conclude(ctx, ls, reply, adapters.Answer{}, net)
			}
		} else {
			return s.conclude(ctx, ls, reply, adapters.Answer{}, net)
		}
	}
	ev := domain.EventAppEnd
	if ans.Continue {
		ev = domain.EventAppContinue
	}
	if ls.Engine, reply, err = domain.Step(ls.Engine, ev); err != nil {
		return Result{}, err
	}
	s.checkScreen(ans.Screen)
	return s.conclude(ctx, ls, reply, ans, net)
}

// call is one call to a URL of the app within d.
func (s *Service) call(ctx context.Context, st Step, ls adapters.LiveSession, target string, d time.Duration) (adapters.Answer, error) {
	if err := sameEnvironment(ls); err != nil {
		return adapters.Answer{}, err
	}
	if err := notPreview(ls); err != nil {
		return adapters.Answer{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	req := adapters.AppRequest{URL: target, Body: st.Body, ContentType: st.ContentType}
	switch {
	case ls.Forward != nil: // the gateway's own request, its text from the forward on
		body, err := st.Gateway.Rewrite(st.Body, strings.Join(ls.Entered[ls.Forward.Since:], "*"))
		if err != nil {
			return adapters.Answer{}, fmt.Errorf("%w: %v", adapters.ErrAppFailed, err)
		}
		req.Body = body
	case ls.App.Mode == string(store.UssdAppModeCallback):
		secret, err := s.Secrets.Open(ctx, SecretKeyID, ls.App.SecretSealed)
		if err != nil {
			return adapters.Answer{}, fmt.Errorf("%w: opening the app's secret: %v", adapters.ErrAppFailed, err)
		}
		req.Secret, req.ContentType = secret, "application/x-www-form-urlencoded"
		req.Body = []byte(url.Values{
			"sessionId": {ls.ID.String()}, "phoneNumber": {"+" + ls.MSISDN}, "networkCode": {ls.Network},
			"serviceCode": {ls.Code}, "text": {strings.Join(ls.Entered, "*")},
		}.Encode())
	}
	return s.Apps.Call(ctx, req)
}

// codeBlocked reports whether a running session's code was suspended or
// released (task 11.6). Without the blocked set it answers false: the
// session goes on (fail open), logged and counted for the alert; new
// sessions are still checked against the database at their start.
func (s *Service) codeBlocked(ctx context.Context, ls adapters.LiveSession) bool {
	if s.Blocked == nil {
		return false
	}
	blocked, err := s.Blocked.Blocked(ctx, ls.CodeID)
	if err != nil {
		s.Metrics.BlockedSetUnavailable()
		s.log().Error("ussd: the blocked codes can't be read; the session goes on", "code_id", ls.CodeID, "error", err)
		return false
	}
	return blocked
}

// coolingOff reports whether a dialled channel was released within the
// pack's cool-off (task 11.6): it shows the pack's released message.
func (s *Service) coolingOff(ctx context.Context, dialled string) bool {
	parent, ext, ok := domain.SplitShared(dialled)
	if !ok || !contains(s.Pack.USSD.LiveParentCodes, parent) {
		return false
	}
	since := s.Clock.Now().Add(-time.Duration(s.Pack.USSD.CooloffDays) * 24 * time.Hour)
	found := false
	err := s.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).FindCoolingOffCode(ctx, store.FindCoolingOffCodeParams{Environment: envLive, Parent: text(parent),
			Since: since, Extension: ext})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		s.log().Error("ussd: reading a cooling-off code", "error", err)
	}
	return found
}

// sameEnvironment is every call site's guard: a session calls only URLs
// of an app in its own environment (the isolation contract).
// notPreview refuses any call for a preview (task 11.8): a live menu
// previewed in the simulator never reaches a URL, even by a bug.
func notPreview(ls adapters.LiveSession) error {
	if ls.Preview {
		return fmt.Errorf("%w: a preview calls no URL", adapters.ErrAppFailed)
	}
	return nil
}

func sameEnvironment(ls adapters.LiveSession) error {
	if ls.App == nil || ls.App.Environment != ls.Environment {
		return fmt.Errorf("%w: the app isn't of the session's environment", adapters.ErrAppFailed)
	}
	return nil
}

// checkScreen counts a screen longer than the pack's, by its encoding; it
// still goes to the user as it is (v3's behaviour).
func (s *Service) checkScreen(screen string) {
	enc, limit := "gsm7", s.Pack.USSD.ScreenChars
	if !gsm7.Fits(screen) {
		enc, limit = "ucs2", s.Pack.USSD.ScreenCharsUCS2
	}
	if units := gsm7.Units(screen); units > limit {
		s.Metrics.LongScreen(enc, units, limit)
	}
}

// conclude saves the step's answer and, for an ended session, records it.
func (s *Service) conclude(ctx context.Context, ls adapters.LiveSession, reply domain.Reply, ans adapters.Answer, net packs.USSDNetwork) (Result, error) {
	now := s.Clock.Now()
	ls.Engine.LastStepAt = now
	ls.LastStep, ls.LastContinue = ls.Engine.Steps, reply.Continue
	switch reply.Kind {
	case domain.ReplyScreen:
		ls.LastReply = ans.Screen
	case domain.ReplyDefault:
		ls.LastReply = ls.App.DefaultMessage
	case domain.ReplyUnavailable:
		ls.LastReply = s.unavailableMessage(ls.App)
	default:
		ls.LastReply = ""
	}
	ttl, due := net.SessionTimeout+s.Grace, now.Add(net.SessionTimeout)
	if ls.Engine.State == domain.StateEnded {
		ttl, due = s.Grace, now
		if ls.Held {
			// Kept until its capture is recorded: the sweep retries a
			// ledger that's down for as long as the hold lives (task 11.7).
			ttl = HoldFor + s.Grace
		}
	}
	switch err := s.Sessions.Save(ctx, ls, ttl, due); {
	case errors.Is(err, adapters.ErrStale):
		stored, gerr := s.Sessions.Get(ctx, ls.Gateway, ls.GatewaySessionID)
		if gerr != nil {
			return Result{}, gerr
		}
		return answered(stored), nil
	case err != nil:
		return Result{}, err
	}
	if ls.Engine.State == domain.StateEnded {
		if err := s.finish(ctx, ls); err != nil {
			s.log().Error("ussd: recording a session; the sweep retries", "tenant_id", ls.TenantID, "error", err)
		}
	}
	return answered(ls), nil
}

// endNotice ends a live session as the gateway says.
func (s *Service) endNotice(ctx context.Context, ls adapters.LiveSession, req adapters.GatewayRequest) error {
	if ls.Engine.State == domain.StateEnded {
		return nil
	}
	ev := req.EndEvent
	if ev == "" { // Success, though v4 hadn't ended it
		ev = domain.EventNetworkEnd
	}
	var reply domain.Reply
	var err error
	if ls.Engine, reply, err = domain.Step(ls.Engine, ev); err != nil {
		return err
	}
	net, _ := s.Pack.USSD.Network(ls.Network)
	_, err = s.conclude(ctx, ls, reply, adapters.Answer{}, net)
	return err
}

// lookup finds the live code dialled (dedicated on its network first,
// then a channel or range on VASPRO's parent code) and its app.
func (s *Service) lookup(ctx context.Context, dialled, network string) (*store.UssdCode, *store.UssdApp, error) {
	var code *store.UssdCode
	var ap *store.UssdApp
	err := s.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var c store.UssdCode
		var err error
		if network != "" {
			c, err = q.FindDedicatedCode(ctx, store.FindDedicatedCodeParams{Environment: envLive, Code: text(dialled), Network: text(network)})
		} else {
			err = pgx.ErrNoRows
		}
		if errors.Is(err, pgx.ErrNoRows) {
			parent, ext, ok := domain.SplitShared(dialled)
			if !ok || !contains(s.Pack.USSD.LiveParentCodes, parent) {
				return nil
			}
			c, err = q.FindSharedCode(ctx, store.FindSharedCodeParams{Environment: envLive, Parent: text(parent), Extension: ext})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		code = &c
		if !c.AppID.Valid {
			return nil
		}
		a, err := q.GetApp(ctx, c.AppID.Bytes)
		if err != nil {
			return err
		}
		if a.Environment != c.Environment { // never another environment's URLs: unavailable
			s.log().Error("ussd: a code's app is of another environment", "tenant_id", c.TenantID, "code_id", c.ID, "app_id", a.ID)
			return nil
		}
		ap = &a
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("ussd: finding the code: %w", err)
	}
	return code, ap, nil
}

func (s *Service) unavailableMessage(a *adapters.AppSnapshot) string {
	if a != nil && a.UnavailableMessage != "" {
		return a.UnavailableMessage
	}
	return s.Pack.USSD.UnavailableMessage
}

func snapshot(a *store.UssdApp) *adapters.AppSnapshot {
	if a == nil {
		return nil
	}
	return &adapters.AppSnapshot{ID: a.ID, Environment: a.Environment, Mode: string(a.Mode), URL: a.Url.String, FailoverURL: a.FailoverUrl.String,
		DefaultMessage: a.DefaultMessage, UnavailableMessage: a.UnavailableMessage.String, SecretSealed: a.SigningSecretSealed}
}

// answered is a session's stored answer to its last step.
func answered(ls adapters.LiveSession) Result {
	return Result{Answer: adapters.Answer{Continue: ls.LastContinue, Screen: ls.LastReply}}
}

func endWith(msg string) Result { return Result{Answer: adapters.Answer{Screen: msg}} }

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

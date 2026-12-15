package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// pinned is a published menu version as a session runs it.
type pinned struct {
	number int
	graph  domain.Graph
}

// pinVersion pins a menu app's current version to the session starting:
// it runs that version to its end, whatever is published meanwhile.
func (s *Service) pinVersion(ctx context.Context, ls *adapters.LiveSession, ap *store.UssdApp) error {
	if ap == nil || ap.Mode != store.UssdAppModeMenu || !ap.CurrentVersionID.Valid {
		return nil
	}
	id := uuid.UUID(ap.CurrentVersionID.Bytes)
	v, err := s.version(ctx, id)
	if err != nil {
		return err
	}
	ls.VersionID, ls.Version = &id, v.number
	return nil
}

// version is a published version, cached: a published version never
// changes (11.1's guard), so a step reads no database.
func (s *Service) version(ctx context.Context, id uuid.UUID) (pinned, error) {
	if v, ok := s.versions.Load(id); ok {
		return v.(pinned), nil
	}
	var row store.UssdMenuVersion
	err := s.Pool.WithRoleTx(ctx, SystemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetVersion(ctx, id)
		return err
	})
	if err != nil {
		return pinned{}, fmt.Errorf("ussd: reading the menu version: %w", err)
	}
	if row.Status != "published" {
		return pinned{}, fmt.Errorf("ussd: menu version %s isn't published", id)
	}
	g, err := domain.ParseGraph(row.Nodes)
	if err != nil {
		return pinned{}, err
	}
	v := pinned{number: int(row.Number), graph: g}
	s.versions.Store(id, v)
	return v, nil
}

// menuStep answers a menu app's step on its pinned version: the start
// node first, then the user's input at the current node. An api_call is
// made within the budget; a forward hands this step and the rest to the
// node's URL. A node that fails with nowhere to go gives the default
// message (app_failed).
func (s *Service) menuStep(ctx context.Context, st Step, ls adapters.LiveSession, net packs.USSDNetwork) (Result, error) {
	g, err := s.graphOf(ctx, ls)
	if err != nil {
		return Result{}, err
	}
	var out domain.Outcome
	var reply *string // the user's reply to an api_call's screen
	if ls.Node == "" {
		out, err = domain.Enter(g, g.Start)
	} else {
		input := ls.Entered[len(ls.Entered)-1]
		if g.Nodes[ls.Node].Kind == domain.NodeAPICall {
			reply = &input
		}
		ls.Inputs[ls.Node] = input
		out, err = domain.Answer(g, ls.Node, input)
	}
	if err == nil && out.Kind == domain.OutCall {
		s.visit(&ls, out.Node)
		ls.Node = out.Node
		if ls.Preview {
			out, err = previewCall(g, out.Node, reply)
		} else {
			out, err = s.apiCall(ctx, ls, g, out.Node, reply, net)
		}
	}
	if err != nil {
		if !errors.Is(err, domain.ErrNoOnError) {
			s.log().Error("ussd: a menu node can't run", "tenant_id", ls.TenantID, "app_id", ls.App.ID, "error", err)
		}
		return s.missed(ctx, ls, net)
	}
	s.visit(&ls, out.Node)
	ls.Node = out.Node
	if out.Kind == domain.OutGated || (out.Kind == domain.OutForward && ls.Preview) {
		// The simulator's placeholder (task 11.8): a draft's node kind that
		// isn't available yet, or a preview's forward, whose URL is never
		// called.
		out = domain.Outcome{Kind: domain.OutScreen, Node: out.Node, Screen: domain.Placeholder(g.Nodes[out.Node])}
	}
	if out.Kind == domain.OutForward {
		n := g.Nodes[out.Node]
		ls.Forward = &adapters.Forward{Node: out.Node, URL: n.URL, FailoverURL: n.FailoverURL, Since: len(ls.Entered)}
		ls.Engine.HasFailover = n.FailoverURL != ""
		return s.ask(ctx, st, ls, net)
	}
	ev := domain.EventAppEnd
	if out.Continue {
		ev = domain.EventAppContinue
	}
	var r domain.Reply
	if ls.Engine, r, err = domain.Step(ls.Engine, ev); err != nil {
		return Result{}, err
	}
	return s.conclude(ctx, ls, r, adapters.Answer{Continue: out.Continue, Screen: out.Screen}, net)
}

// missed ends the step as the app's failure: the default message.
func (s *Service) missed(ctx context.Context, ls adapters.LiveSession, net packs.USSDNetwork) (Result, error) {
	var r domain.Reply
	var err error
	if ls.Engine, r, err = domain.Step(ls.Engine, domain.EventAppMissed); err != nil {
		return Result{}, err
	}
	return s.conclude(ctx, ls, r, adapters.Answer{}, net)
}

// visit adds node to the nodes the session entered, once per entry.
func (s *Service) visit(ls *adapters.LiveSession, node string) {
	if n := len(ls.Visited); (n > 0 && ls.Visited[n-1] == node) || n >= adapters.MaxVisited {
		return
	}
	ls.Visited = append(ls.Visited, node)
}

// apiCallBody is what an api_call node sends (data model §14).
type apiCallBody struct {
	SessionID   string            `json:"session_id"`
	PhoneNumber string            `json:"phone_number"`
	Network     string            `json:"network"`
	ServiceCode string            `json:"service_code"`
	StartedAt   time.Time         `json:"started_at"`
	SentAt      time.Time         `json:"sent_at"`
	Node        string            `json:"node"`
	Input       *string           `json:"input"`
	Inputs      map[string]string `json:"inputs"`
}

// apiCall calls an api_call node's URL within the budget less the margin,
// signed with the app's secret, and follows its answer: a declared
// branch, or a screen (the session stays on the node); anything else is
// its on_error node, else domain.ErrNoOnError.
func (s *Service) apiCall(ctx context.Context, ls adapters.LiveSession, g domain.Graph, node string, reply *string, net packs.USSDNetwork) (domain.Outcome, error) {
	n := g.Nodes[node]
	start := s.Clock.Now()
	at, _ := domain.Deadlines(start, net.ResponseBudget, s.Pack.USSD.BudgetMargin, false)
	ans, err := s.callAPI(ctx, ls, n.URL, node, reply, start, at.Sub(start))
	if err != nil {
		s.log().Warn("ussd: an api_call failed", "tenant_id", ls.TenantID, "app_id", ls.App.ID, "node", node, "error", err)
		return domain.AfterCall(g, node, "", false)
	}
	if ans.Branch != "" {
		if _, ok := n.Branches[ans.Branch]; !ok {
			s.log().Warn("ussd: an api_call answered a branch its node doesn't declare", "tenant_id", ls.TenantID,
				"app_id", ls.App.ID, "node", node)
		}
		out, err := domain.AfterCall(g, node, ans.Branch, true)
		if err == nil && out.Kind != domain.OutScreen {
			return domain.Outcome{}, fmt.Errorf("%w: an api_call's branch leads to another call", domain.ErrBadNode)
		}
		return out, err
	}
	s.checkScreen(ans.Screen)
	return domain.Outcome{Kind: domain.OutScreen, Node: node, Screen: ans.Screen, Continue: ans.Continue}, nil
}

func (s *Service) callAPI(ctx context.Context, ls adapters.LiveSession, target, node string, reply *string, now time.Time, d time.Duration) (adapters.APIAnswer, error) {
	if err := sameEnvironment(ls); err != nil {
		return adapters.APIAnswer{}, err
	}
	if err := notPreview(ls); err != nil {
		return adapters.APIAnswer{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	secret, err := s.Secrets.Open(ctx, SecretKeyID, ls.App.SecretSealed)
	if err != nil {
		return adapters.APIAnswer{}, fmt.Errorf("%w: opening the app's secret: %v", adapters.ErrAppFailed, err)
	}
	body, err := json.Marshal(apiCallBody{SessionID: ls.ID.String(), PhoneNumber: "+" + ls.MSISDN, Network: ls.Network,
		ServiceCode: ls.Code, StartedAt: ls.StartedAt, SentAt: now, Node: node, Input: reply, Inputs: ls.Inputs})
	if err != nil {
		return adapters.APIAnswer{}, err
	}
	return s.Apps.CallAPI(ctx, adapters.AppRequest{URL: target, Body: body, ContentType: "application/json", Secret: secret})
}

// graphOf is the session's menu: its draft as copied at the start (the
// simulator's, task 11.8), else its pinned published version.
func (s *Service) graphOf(ctx context.Context, ls adapters.LiveSession) (domain.Graph, error) {
	if ls.Draft != nil {
		g, err := domain.ParseGraph(ls.Draft)
		if err != nil {
			return domain.Graph{}, fmt.Errorf("ussd: the session's draft: %w", err)
		}
		return g, nil
	}
	v, err := s.version(ctx, *ls.VersionID)
	if err != nil {
		return domain.Graph{}, err
	}
	return v.graph, nil
}

// previewCall runs a preview's api_call (task 11.8): no URL is called;
// entered, it shows the branches to pick (the session stays on the
// node); answered, the pick is followed as the URL's answer would be.
func previewCall(g domain.Graph, node string, reply *string) (domain.Outcome, error) {
	n := g.Nodes[node]
	screen := domain.Outcome{Kind: domain.OutScreen, Node: node, Screen: domain.PreviewCallScreen(n), Continue: true}
	if reply == nil {
		return screen, nil
	}
	branch, ok, valid := domain.PreviewPick(n, *reply)
	if !valid {
		return screen, nil
	}
	out, err := domain.AfterCall(g, node, branch, ok)
	if err == nil && out.Kind != domain.OutScreen && out.Kind != domain.OutGated {
		return domain.Outcome{}, fmt.Errorf("%w: an api_call's branch leads to another call", domain.ErrBadNode)
	}
	return out, err
}

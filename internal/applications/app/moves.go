package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// mover moves an application's items, in the client's transaction: each
// move is the state machine's (domain.Decide), the item's row, its
// history (which the database requires in the same transaction) and
// application.status_changed, together.
type mover struct {
	tx    pgx.Tx
	q     *store.Queries
	app   store.ApplicationsApplication
	items []store.ApplicationsApplicationItem
	ref   *string // the ticket's reference; nil before submission
	now   time.Time
	// sla and loc time staff's steps (the pack's applications.sla in the
	// country's zone); nil sla times nothing.
	sla *packs.ApplicationSLA
	loc *time.Location
	// docs are the document types the pack requires for the kind: the
	// ticket's checklist (task 10.7b).
	docs []string
}

// newMover is a mover for an application in its client's transaction.
func (s *Service) newMover(tx pgx.Tx, q *store.Queries, row store.ApplicationsApplication, items []store.ApplicationsApplicationItem, ref *string, now time.Time) *mover {
	m := &mover{tx: tx, q: q, app: row, items: items, ref: ref, now: now, loc: time.UTC}
	if p, ok := s.Packs[row.CountryCode]; ok {
		if p.Applications != nil {
			m.sla = &p.Applications.SLA
			m.docs = p.Applications.Kinds[string(row.Kind)].RequiredDocuments
		}
		if loc, err := time.LoadLocation(p.Timezone); err == nil {
			m.loc = loc
		}
	}
	return m
}

// move moves items[i] by event; a move the state machine refuses is
// VAL-4035, naming the network.
func (m *mover) move(ctx context.Context, i int, event domain.Event, actor domain.Actor, actorID uuid.UUID, reason *string) error {
	it := m.items[i]
	from := domain.State(it.State)
	to, err := domain.Decide(domain.Move{From: from, Event: event, Actor: actor, Kind: domain.Kind(m.app.Kind),
		Sandbox: m.app.Environment == EnvSandbox})
	if err != nil {
		return refuse(problem.VAL4035, "%s can't %s from %s", it.Network, event, from)
	}
	moved, err := m.q.MoveItem(ctx, store.MoveItemParams{ToState: store.ApplicationsItemState(to), At: m.now, Reason: text(reason),
		ID: it.ID, FromState: it.State})
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse(problem.VAL4035, "%s has moved on; read it again", it.Network)
	}
	if err != nil {
		return fmt.Errorf("app: moving %s: %w", it.Network, err)
	}
	var who pgtype.UUID
	if actor != domain.ActorSystem {
		who = pgtype.UUID{Bytes: actorID, Valid: true}
	}
	change, err := m.q.RecordStateChange(ctx, store.RecordStateChangeParams{ID: newID(), TenantID: it.TenantID, ItemID: it.ID,
		FromState: it.State, ToState: moved.State, Event: string(event), Actor: string(actor), ActorID: who,
		Reason: text(reason), At: m.now})
	if err != nil {
		return fmt.Errorf("app: recording %s's move: %w", it.Network, err)
	}
	m.items[i] = moved
	if err := m.time(ctx, moved, from, to); err != nil {
		return err
	}
	if err := m.closeIfDone(ctx); err != nil {
		return err
	}
	if err := m.announce(ctx, moved, from, to, event, reason); err != nil {
		return err
	}
	return m.notify(ctx, change.ID, to, actor)
}

// notify records the move's dashboard notification, once per change; a
// live move the client didn't make that needs its action is also due an
// email (domain.Emailed, task 10.6), which RunNotifications sends.
func (m *mover) notify(ctx context.Context, changeID uuid.UUID, to domain.State, actor domain.Actor) error {
	status, next := "none", pgtype.Timestamptz{}
	if m.app.Environment == EnvLive && domain.Emailed(to, actor) {
		status, next = "pending", pgtype.Timestamptz{Time: m.now, Valid: true}
	}
	if _, err := m.q.CreateNotification(ctx, store.CreateNotificationParams{ID: newID(), TenantID: m.app.TenantID,
		StateChangeID: changeID, EmailStatus: status, EmailNextAt: next, CreatedAt: m.now}); err != nil {
		return fmt.Errorf("app: recording the notification: %w", err)
	}
	return nil
}

// time stops the item's SLA timer when its staff step ends and starts the
// next step's. A move within one step (submitted to sourcing) keeps its
// timer; sandbox items have none.
func (m *mover) time(ctx context.Context, it store.ApplicationsApplicationItem, from, to domain.State) error {
	kind := domain.Kind(m.app.Kind)
	was, now := domain.PhaseOf(from, kind), domain.PhaseOf(to, kind)
	if was == now {
		return nil
	}
	if _, err := m.q.StopTimers(ctx, store.StopTimersParams{At: m.now, ItemID: it.ID}); err != nil {
		return fmt.Errorf("app: stopping %s's timer: %w", it.Network, err)
	}
	if now == domain.PhaseNone || m.app.Environment != EnvLive || m.sla == nil {
		return nil
	}
	step := m.sla.Sourcing
	if now == domain.PhaseApplying {
		step = m.sla.Applying
	}
	if _, err := m.q.StartTimer(ctx, store.StartTimerParams{ID: newID(), TenantID: it.TenantID, ItemID: it.ID, Phase: string(now),
		StartedAt: m.now, WarnAt: domain.AddWorkingDays(m.now, step.WarnWorkingDays, m.loc),
		BreachAt: domain.AddWorkingDays(m.now, step.BreachWorkingDays, m.loc)}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("app: starting %s's timer: %w", it.Network, err)
	}
	return nil
}

// closeIfDone closes the ticket once every network is active or ended.
func (m *mover) closeIfDone(ctx context.Context) error {
	for _, it := range m.items {
		st := domain.State(it.State)
		if st != domain.StateActive && !st.Final() {
			return nil
		}
	}
	if _, err := m.q.CloseTicket(ctx, store.CloseTicketParams{At: m.now, ApplicationID: m.app.ID}); err != nil {
		return fmt.Errorf("app: closing the ticket: %w", err)
	}
	return nil
}

// statusChanged is application.status_changed's data
// (docs/events/application.status_changed.schema.json).
type statusChanged struct {
	TenantID      uuid.UUID      `json:"tenant_id"`
	Environment   string         `json:"environment"`
	ApplicationID uuid.UUID      `json:"application_id"`
	Reference     *string        `json:"reference"`
	ItemID        uuid.UUID      `json:"item_id"`
	Kind          string         `json:"kind"`
	Network       string         `json:"network"`
	Label         *string        `json:"label"`
	FromState     string         `json:"from_state"`
	ToState       string         `json:"to_state"`
	Event         string         `json:"event"`
	Summary       summaryPayload `json:"summary"`
	Reason        *string        `json:"reason"`
	ChangedAt     time.Time      `json:"changed_at"`
}

type summaryPayload struct {
	State  string `json:"state"`
	Partly bool   `json:"partly"`
}

func (m *mover) announce(ctx context.Context, it store.ApplicationsApplicationItem, from, to domain.State, event domain.Event, reason *string) error {
	sum, err := domain.Summarise(states(m.items))
	if err != nil {
		return fmt.Errorf("app: summarising: %w", err)
	}
	data := statusChanged{
		TenantID: it.TenantID, Environment: m.app.Environment, ApplicationID: m.app.ID, Reference: m.ref, ItemID: it.ID,
		Kind: string(m.app.Kind), Network: it.Network, Label: ptr(it.Label), FromState: string(from), ToState: string(to),
		Event: string(event), Summary: summaryPayload{State: string(sum.State), Partly: sum.Partly}, Reason: reason, ChangedAt: m.now,
	}
	env, err := events.New(newID(), "application.status_changed", 1, it.TenantID, m.now, "", data)
	if err != nil {
		return fmt.Errorf("app: building the event: %w", err)
	}
	if err := outbox.Write(ctx, m.tx, "application_item", it.ID, env); err != nil {
		return fmt.Errorf("app: writing the event: %w", err)
	}
	return nil
}

func states(items []store.ApplicationsApplicationItem) []domain.State {
	out := make([]domain.State, len(items))
	for i, it := range items {
		out[i] = domain.State(it.State)
	}
	return out
}

// load is an application as its client sees it.
func load(ctx context.Context, q *store.Queries, row store.ApplicationsApplication) (Application, error) {
	apps, err := loadMany(ctx, q, []store.ApplicationsApplication{row})
	if err != nil {
		return Application{}, err
	}
	return apps[0], nil
}

// loadMany loads applications with their items and references in two
// queries.
func loadMany(ctx context.Context, q *store.Queries, rows []store.ApplicationsApplication) ([]Application, error) {
	idList := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		idList[i] = r.ID
	}
	items, err := q.ListItemsOf(ctx, idList)
	if err != nil {
		return nil, fmt.Errorf("app: reading items: %w", err)
	}
	tickets, err := q.ListTicketsOf(ctx, idList)
	if err != nil {
		return nil, fmt.Errorf("app: reading tickets: %w", err)
	}
	itemIDs := make([]uuid.UUID, len(items))
	for i, it := range items {
		itemIDs[i] = it.ID
	}
	opts, err := q.ListOptionsOf(ctx, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("app: reading options: %w", err)
	}
	optsOf := map[uuid.UUID][]Option{}
	for _, o := range opts {
		if o.Status != "offered" && o.Status != "chosen" {
			continue
		}
		opt := Option{ID: o.ID, Round: int(o.Round), Code: o.Code, Currency: o.Currency, SetupFeeMinor: o.SetupFeeMinor,
			RecurringFeeMinor: o.RecurringFeeMinor, Interval: o.Interval, PricesIncludeTax: o.PricesIncludeTax, Status: o.Status}
		if o.HeldUntil.Valid {
			at := o.HeldUntil.Time
			opt.HeldUntil = &at
		}
		optsOf[o.ItemID] = append(optsOf[o.ItemID], opt)
	}
	byApp := map[uuid.UUID][]store.ApplicationsApplicationItem{}
	for _, it := range items {
		byApp[it.ApplicationID] = append(byApp[it.ApplicationID], it)
	}
	refs := map[uuid.UUID]string{}
	for _, t := range tickets {
		refs[t.ApplicationID] = domain.Reference(t.Number)
	}
	out := make([]Application, len(rows))
	for i, r := range rows {
		a := Application{ID: r.ID, TenantID: r.TenantID, Kind: domain.Kind(r.Kind), Environment: r.Environment,
			CountryCode: r.CountryCode, Currency: r.Currency, Name: ptr(r.Name), Preference: ptr(r.Preference),
			Purpose: r.Purpose, DocumentIDs: r.DocumentIds, CreatedAt: r.CreatedAt}
		if a.DocumentIDs == nil {
			a.DocumentIDs = []uuid.UUID{}
		}
		if ref, ok := refs[r.ID]; ok {
			a.Reference = &ref
		}
		if r.SubmittedAt.Valid {
			at := r.SubmittedAt.Time
			a.SubmittedAt = &at
		}
		its := byApp[r.ID]
		for _, it := range its {
			a.Items = append(a.Items, Item{ID: it.ID, Network: it.Network, State: domain.State(it.State), Label: ptr(it.Label),
				Reason: ptr(it.Reason), MNOReference: ptr(it.MnoReference), StateChangedAt: it.StateChangedAt, Options: optsOf[it.ID]})
		}
		if a.Status, err = domain.Summarise(states(its)); err != nil {
			return nil, fmt.Errorf("app: summarising %s: %w", r.ID, err)
		}
		out[i] = a
	}
	return out, nil
}

func newID() uuid.UUID { return ids.MustNew() }

func text(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

func ptr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	s := t.String
	return &s
}

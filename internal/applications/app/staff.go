package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// systemRole reads across clients (migration 20261208090000).
const systemRole = "applications_system"

// Limits on what staff write.
const (
	maxOptions      = 10
	maxCode         = 64
	maxNote         = 4000
	maxMNOReference = 100
)

// Staff is a VASPRO staff member as the gateway forwarded them.
type Staff struct {
	User    uuid.UUID
	Session uuid.UUID
}

// OptionInput is one operator option as staff record it.
type OptionInput struct {
	Code              string
	SetupFeeMinor     int64
	RecurringFeeMinor int64
	Interval          string
	PricesIncludeTax  bool
	HeldUntil         *time.Time
}

// Ticket is an application's ops ticket as staff see it.
type Ticket struct {
	ID          uuid.UUID
	Reference   string
	Application Application
	AssigneeID  *uuid.UUID
	OpenedAt    time.Time
	ClosedAt    *time.Time
	Checklist   []CheckLine
	Expiries    []Expiry
	Notes       []Note
	History     []Change
	Timers      []Timer
}

// Note is a staff note on a ticket.
type Note struct {
	ID              uuid.UUID
	Network         *string
	AuthorID        uuid.UUID
	Body            string
	VisibleToClient bool
	CreatedAt       time.Time
}

// Change is one recorded move of an item.
type Change struct {
	Network string
	From    string
	To      string
	Event   string
	Actor   string
	ActorID *uuid.UUID
	Reason  *string
	At      time.Time
}

// Timer is an SLA timer on an item's staff step.
type Timer struct {
	Network    string
	Phase      string
	StartedAt  time.Time
	WarnAt     time.Time
	BreachAt   time.Time
	WarnedAt   *time.Time
	BreachedAt *time.Time
	StoppedAt  *time.Time
}

// QueueFilter narrows staff's queue.
type QueueFilter struct {
	Assignee  *uuid.UUID
	Reference string // APP-000042: one ticket, open or closed
	Tenant    *uuid.UUID
	Kind      domain.Kind
	Network   string
	State     domain.State
	Cursor    string
	Limit     int
}

// QueuePage is one page of staff's queue.
type QueuePage struct {
	Tickets    []Ticket
	NextCursor string
}

// NoteInput is a note as staff write it; Network names one of the
// application's networks, or none.
type NoteInput struct {
	Network         string
	Body            string
	VisibleToClient bool
}

// requireStaff asks identity, on every call, whether st is staff.
func (s *Service) requireStaff(ctx context.Context, st Staff) error {
	if st.User == uuid.Nil {
		return ErrStaffOnly
	}
	ok, err := s.Identity.IsStaff(ctx, st.User)
	if err != nil {
		return fmt.Errorf("app: checking staff: %w", err)
	}
	if !ok {
		return ErrStaffOnly
	}
	return nil
}

func (s *Service) requireStepUp(ctx context.Context, st Staff) error {
	ok, err := s.Identity.IsStepUpFresh(ctx, st.User, st.Session)
	if err != nil {
		return fmt.Errorf("app: checking step-up: %w", err)
	}
	if !ok {
		return ErrStepUpRequired
	}
	return nil
}

// tenantOf finds a live application's account across clients. Sandbox
// applications never reach staff, so they're not found.
func (s *Service) tenantOf(ctx context.Context, app uuid.UUID) (uuid.UUID, error) {
	var tenant uuid.UUID
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		row, err := store.New(tx).GetApplication(ctx, app)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.Environment != EnvLive) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("app: finding the application: %w", err)
		}
		tenant = row.TenantID
		return nil
	})
	return tenant, err
}

// staffWork is fn on a live application, locked in its client's
// transaction, by staff; it answers the ticket as it then is.
type staffWork func(ctx context.Context, m *mover) error

func (s *Service) staffDo(ctx context.Context, st Staff, app uuid.UUID, stepUp bool, fn staffWork) (Ticket, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return Ticket{}, err
	}
	if stepUp {
		if err := s.requireStepUp(ctx, st); err != nil {
			return Ticket{}, err
		}
	}
	tenant, err := s.tenantOf(ctx, app)
	if err != nil {
		return Ticket{}, err
	}
	var out Ticket
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, Caller{}, app)
		if err != nil {
			return err
		}
		ref, err := reference(ctx, q, app)
		if err != nil {
			return err
		}
		if fn != nil {
			if err := fn(ctx, s.newMover(tx, q, row, items, ref, s.Clock.Now().UTC())); err != nil {
				return err
			}
		}
		docs := []string(nil)
		if p := s.Packs[row.CountryCode]; p != nil && p.Applications != nil {
			docs = p.Applications.Kinds[string(row.Kind)].RequiredDocuments
		}
		out, err = ticketOf(ctx, q, row, docs)
		return err
	})
	return out, err
}

// itemIndex is the application's item on network.
func (m *mover) itemIndex(network string) (int, error) {
	i := indexOfNetwork(m.items, network)
	if i < 0 {
		return 0, refuse(problem.VAL4000, "the application isn't for %s", network)
	}
	return i, nil
}

// Ticket reads an application's ticket.
func (s *Service) Ticket(ctx context.Context, st Staff, app uuid.UUID) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, nil)
}

// Assign gives the ticket to a staff member, or nobody.
func (s *Service) Assign(ctx context.Context, st Staff, app uuid.UUID, assignee *uuid.UUID) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		t, err := m.q.GetTicketByApplication(ctx, app)
		if err != nil {
			return fmt.Errorf("app: reading the ticket: %w", err)
		}
		var who pgtype.UUID
		if assignee != nil {
			who = pgtype.UUID{Bytes: *assignee, Valid: true}
		}
		if _, err := m.q.AssignTicket(ctx, store.AssignTicketParams{ID: t.ID, AssigneeID: who}); err != nil {
			return fmt.Errorf("app: assigning: %w", err)
		}
		return nil
	})
}

// AddNote writes a note on the ticket, about one network or all.
func (s *Service) AddNote(ctx context.Context, st Staff, app uuid.UUID, in NoteInput) (Ticket, error) {
	body := strings.TrimSpace(in.Body)
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		if body == "" || utf8.RuneCountInString(body) > maxNote {
			return refuse(problem.VAL4000, "a note is 1 to %d characters", maxNote)
		}
		var about pgtype.UUID
		if in.Network != "" {
			i, err := m.itemIndex(in.Network)
			if err != nil {
				return err
			}
			about = pgtype.UUID{Bytes: m.items[i].ID, Valid: true}
		}
		t, err := m.q.GetTicketByApplication(ctx, app)
		if err != nil {
			return fmt.Errorf("app: reading the ticket: %w", err)
		}
		if _, err := m.q.AddTicketNote(ctx, store.AddTicketNoteParams{ID: newID(), TenantID: m.app.TenantID, TicketID: t.ID,
			ItemID: about, AuthorID: st.User, Body: body, VisibleToClient: in.VisibleToClient, CreatedAt: m.now}); err != nil {
			return fmt.Errorf("app: adding the note: %w", err)
		}
		return nil
	})
}

// StartSourcing: staff are asking the operator for a code's options.
func (s *Service) StartSourcing(ctx context.Context, st Staff, app uuid.UUID, network string) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.startSourcing(ctx, i, st)
	})
}

// OfferOptions records a round of the operator's options and hands the
// choice to the client.
func (s *Service) OfferOptions(ctx context.Context, st Staff, app uuid.UUID, network string, opts []OptionInput) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		if err := checkOptions(domain.Kind(m.app.Kind), opts); err != nil {
			return err
		}
		if _, err := m.offer(ctx, i, opts, st.User); err != nil {
			return err
		}
		return m.move(ctx, i, domain.EventOfferOptions, domain.ActorStaff, st.User, nil)
	})
}

// StartApplying: staff file a sender ID with the operator, recording its
// one option (the name and its fees) as chosen.
func (s *Service) StartApplying(ctx context.Context, st Staff, app uuid.UUID, network string, opt OptionInput) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.startApplying(ctx, i, st, opt)
	})
}

// SetMNOReference records the operator's reference for a network.
func (s *Service) SetMNOReference(ctx context.Context, st Staff, app uuid.UUID, network, ref string) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.setMNOReference(ctx, i, ref)
	})
}

// Approve: the operator approved the network's code or name. With a
// setup fee, billing invoices it (RunPayments); with none, it's active at
// once (data model §13).
func (s *Service) Approve(ctx context.Context, st Staff, app uuid.UUID, network string) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.approve(ctx, i, st)
	})
}

// Reject: the operator or VASPRO refused it, for a reason the client is
// told; its options go back. A fresh step-up is required.
func (s *Service) Reject(ctx context.Context, st Staff, app uuid.UUID, network, reason string) (Ticket, error) {
	return s.staffDo(ctx, st, app, true, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.reject(ctx, i, st, reason)
	})
}

// ChooseOption is the client's choice of one offered option.
func (s *Service) ChooseOption(ctx context.Context, c Caller, tenant, app uuid.UUID, network string, option uuid.UUID) (Application, error) {
	return s.clientDo(ctx, c, tenant, app, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		if err := m.decide(i, domain.EventChooseOption, domain.ActorClient); err != nil {
			return err
		}
		if err := m.choose(ctx, i, option); err != nil {
			return err
		}
		return m.move(ctx, i, domain.EventChooseOption, domain.ActorClient, c.actorID(), nil)
	})
}

// RequestMoreOptions: none of the options suit; the round is superseded
// and staff source another.
func (s *Service) RequestMoreOptions(ctx context.Context, c Caller, tenant, app uuid.UUID, network string) (Application, error) {
	return s.clientDo(ctx, c, tenant, app, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		if err := m.decide(i, domain.EventRequestMore, domain.ActorClient); err != nil {
			return err
		}
		if _, err := m.q.SupersedeOptions(ctx, m.items[i].ID); err != nil {
			return fmt.Errorf("app: superseding the options: %w", err)
		}
		return m.move(ctx, i, domain.EventRequestMore, domain.ActorClient, c.actorID(), nil)
	})
}

// clientDo is fn on an application the client may change, locked.
func (s *Service) clientDo(ctx context.Context, c Caller, tenant, app uuid.UUID, fn staffWork) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Application{}, err
	}
	var out Application
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, c, app)
		if err != nil {
			return err
		}
		ref, err := reference(ctx, q, app)
		if err != nil {
			return err
		}
		if err := fn(ctx, s.newMover(tx, q, row, items, ref, s.Clock.Now().UTC())); err != nil {
			return err
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// decide refuses a move the state machine won't make, before anything is
// written for it.
func (m *mover) decide(i int, event domain.Event, actor domain.Actor) error {
	it := m.items[i]
	if _, err := domain.Decide(domain.Move{From: domain.State(it.State), Event: event, Actor: actor,
		Kind: domain.Kind(m.app.Kind), Sandbox: m.app.Environment == EnvSandbox}); err != nil {
		return refuse(problem.VAL4035, "%s can't %s from %s", it.Network, event, it.State)
	}
	return nil
}

// offer records a round of options for items[i], in the application's
// currency, and returns their IDs.
func (m *mover) offer(ctx context.Context, i int, opts []OptionInput, by uuid.UUID) ([]uuid.UUID, error) {
	last, err := m.q.LastRound(ctx, m.items[i].ID)
	if err != nil {
		return nil, fmt.Errorf("app: reading the last round: %w", err)
	}
	var ids []uuid.UUID
	for _, o := range opts {
		var held pgtype.Timestamptz
		if o.HeldUntil != nil {
			held = pgtype.Timestamptz{Time: *o.HeldUntil, Valid: true}
		}
		row, err := m.q.CreateOption(ctx, store.CreateOptionParams{ID: newID(), TenantID: m.app.TenantID, ItemID: m.items[i].ID,
			Round: last + 1, Code: strings.TrimSpace(o.Code), Currency: m.app.Currency, SetupFeeMinor: o.SetupFeeMinor,
			RecurringFeeMinor: o.RecurringFeeMinor, Interval: o.Interval, PricesIncludeTax: o.PricesIncludeTax,
			HeldUntil: held, OfferedBy: by, CreatedAt: m.now})
		if err != nil {
			return nil, fmt.Errorf("app: recording an option: %w", err)
		}
		ids = append(ids, row.ID)
	}
	return ids, nil
}

// choose makes option items[i]'s chosen one and its label.
func (m *mover) choose(ctx context.Context, i int, option uuid.UUID) error {
	it := m.items[i]
	o, err := m.q.GetOptionForUpdate(ctx, option)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && o.ItemID != it.ID) {
		return refuse(problem.VAL4000, "that isn't one of %s's options", it.Network)
	}
	if err != nil {
		return fmt.Errorf("app: reading the option: %w", err)
	}
	if _, err := m.q.ChooseOption(ctx, store.ChooseOptionParams{ID: option, ItemID: it.ID}); errors.Is(err, pgx.ErrNoRows) || isUniqueViolation(err) {
		return refuse(problem.VAL4035, "that option isn't on offer any more")
	} else if err != nil {
		return fmt.Errorf("app: choosing the option: %w", err)
	}
	moved, err := m.q.SetChosenOption(ctx, store.SetChosenOptionParams{OptionID: option, Label: o.Code, ID: it.ID})
	if err != nil {
		return fmt.Errorf("app: recording the choice: %w", err)
	}
	m.items[i] = moved
	return nil
}

// dialledUSSD is a USSD code as dialled (task 11.6): USSD registers the
// chosen one when it goes live, and refuses a label it can't read.
var dialledUSSD = regexp.MustCompile(`^\*[0-9]{2,10}(\*[0-9]{1,10}){0,5}#$`)

// checkOptions checks a round staff record for an application of kind.
func checkOptions(kind domain.Kind, opts []OptionInput) error {
	if len(opts) == 0 || len(opts) > maxOptions {
		return refuse(problem.VAL4000, "a round has 1 to %d options", maxOptions)
	}
	seen := map[string]bool{}
	for _, o := range opts {
		code := strings.TrimSpace(o.Code)
		switch {
		case code == "" || utf8.RuneCountInString(code) > maxCode:
			return refuse(problem.VAL4000, "an option's code is 1 to %d characters", maxCode)
		case kind == domain.KindUSSDCode && !dialledUSSD.MatchString(code):
			return refuse(problem.VAL4000, "a USSD code's option is the code as dialled, e.g. *384*77#")
		case seen[code]:
			return refuse(problem.VAL4000, "%s is offered twice", code)
		case o.SetupFeeMinor < 0 || o.RecurringFeeMinor < 0:
			return refuse(problem.VAL4000, "fees are 0 or more")
		case o.Interval != "month" && o.Interval != "year":
			return refuse(problem.VAL4000, "a recurring fee is monthly or yearly")
		}
		seen[code] = true
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ticketOf is the ticket as staff see it.
func ticketOf(ctx context.Context, q *store.Queries, row store.ApplicationsApplication, docs []string) (Ticket, error) {
	a, err := load(ctx, q, row)
	if err != nil {
		return Ticket{}, err
	}
	t, err := q.GetTicketByApplication(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading the ticket: %w", err)
	}
	out := ticketHead(t, a)
	networkOf := map[uuid.UUID]string{}
	for _, it := range a.Items {
		networkOf[it.ID] = it.Network
	}
	checks, err := q.ListChecks(ctx, t.ID)
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading the checklist: %w", err)
	}
	byType := map[string]store.ApplicationsTicketCheck{}
	for _, c := range checks {
		byType[c.DocumentType] = c
	}
	for _, d := range docs {
		line := CheckLine{DocumentType: d}
		if c, ok := byType[d]; ok {
			v, by, at := c.Verified, c.CheckedBy, c.CheckedAt
			line.Verified, line.Note, line.CheckedBy, line.CheckedAt = &v, ptr(c.Note), &by, &at
		}
		out.Checklist = append(out.Checklist, line)
	}
	itemsOf, err := q.ListItems(ctx, row.ID)
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading items: %w", err)
	}
	for _, it := range itemsOf {
		if it.OperatorExpiresOn.Valid && (it.State == store.ApplicationsItemStateActive || it.State == store.ApplicationsItemStateSuspended) {
			out.Expiries = append(out.Expiries, Expiry{Network: it.Network, ExpiresOn: it.OperatorExpiresOn.Time, RenewalNotifiedAt: when(it.RenewalNotifiedAt)})
		}
	}
	notes, err := q.ListTicketNotes(ctx, t.ID)
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading notes: %w", err)
	}
	for _, n := range notes {
		note := Note{ID: n.ID, AuthorID: n.AuthorID, Body: n.Body, VisibleToClient: n.VisibleToClient, CreatedAt: n.CreatedAt}
		if n.ItemID.Valid {
			net := networkOf[uuid.UUID(n.ItemID.Bytes)]
			note.Network = &net
		}
		out.Notes = append(out.Notes, note)
	}
	changes, err := q.ListStateChangesOf(ctx, row.ID)
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading history: %w", err)
	}
	for _, c := range changes {
		ch := Change{Network: networkOf[c.ItemID], From: string(c.FromState), To: string(c.ToState), Event: c.Event,
			Actor: c.Actor, Reason: ptr(c.Reason), At: c.At}
		if c.ActorID.Valid {
			id := uuid.UUID(c.ActorID.Bytes)
			ch.ActorID = &id
		}
		out.History = append(out.History, ch)
	}
	timers, err := q.ListTimersOf(ctx, row.ID)
	if err != nil {
		return Ticket{}, fmt.Errorf("app: reading timers: %w", err)
	}
	for _, tm := range timers {
		out.Timers = append(out.Timers, Timer{Network: networkOf[tm.ItemID], Phase: tm.Phase, StartedAt: tm.StartedAt,
			WarnAt: tm.WarnAt, BreachAt: tm.BreachAt, WarnedAt: when(tm.WarnedAt), BreachedAt: when(tm.BreachedAt), StoppedAt: when(tm.StoppedAt)})
	}
	return out, nil
}

func ticketHead(t store.ApplicationsOpsTicket, a Application) Ticket {
	out := Ticket{ID: t.ID, Reference: domain.Reference(t.Number), Application: a, OpenedAt: t.OpenedAt, ClosedAt: when(t.ClosedAt)}
	if t.AssigneeID.Valid {
		id := uuid.UUID(t.AssigneeID.Bytes)
		out.AssigneeID = &id
	}
	return out
}

func when(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	at := t.Time
	return &at
}

// Queue is staff's queue: live applications' open tickets, oldest first.
func (s *Service) Queue(ctx context.Context, st Staff, f QueueFilter) (QueuePage, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return QueuePage{}, err
	}
	limit := f.Limit
	if limit == 0 {
		limit = defaultPageSize
	}
	if limit < 1 || limit > maxPageSize {
		return QueuePage{}, refuse(problem.VAL4000, "limit is 1 to %d", maxPageSize)
	}
	p := store.ListStaffQueueParams{Max: int32(limit + 1)} //nolint:gosec // limit is 1 to 100
	if f.Assignee != nil {
		p.Assignee = pgtype.UUID{Bytes: *f.Assignee, Valid: true}
	}
	if err := queueFilters(&p, f); err != nil {
		return QueuePage{}, err
	}
	if f.Cursor != "" {
		at, id, err := parseCursor(f.Cursor)
		if err != nil {
			return QueuePage{}, refuse(problem.VAL4000, "the cursor isn't one this queue gave")
		}
		p.AfterOpenedAt = pgtype.Timestamptz{Time: at, Valid: true}
		p.AfterID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var page QueuePage
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		tickets, err := q.ListStaffQueue(ctx, p)
		if err != nil {
			return fmt.Errorf("app: reading the queue: %w", err)
		}
		if len(tickets) > limit {
			tickets = tickets[:limit]
			last := tickets[limit-1]
			page.NextCursor = cursor(last.OpenedAt, last.ID)
		}
		ids := make([]uuid.UUID, len(tickets))
		for i, t := range tickets {
			ids[i] = t.ApplicationID
		}
		rows, err := q.ListApplicationsByID(ctx, ids)
		if err != nil {
			return fmt.Errorf("app: reading applications: %w", err)
		}
		apps, err := loadMany(ctx, q, rows)
		if err != nil {
			return err
		}
		byID := map[uuid.UUID]Application{}
		for _, a := range apps {
			byID[a.ID] = a
		}
		for _, t := range tickets {
			page.Tickets = append(page.Tickets, ticketHead(t, byID[t.ApplicationID]))
		}
		return nil
	})
	return page, err
}

// queueFilters narrows the queue to one ticket (by reference, open or
// closed), account, kind, or a network and/or state (task 10.7b).
func queueFilters(p *store.ListStaffQueueParams, f QueueFilter) error {
	if f.Reference != "" {
		n, ok := domain.ParseReference(f.Reference)
		if !ok {
			return refuse(problem.VAL4000, "%q isn't a reference (APP- and six digits)", f.Reference)
		}
		p.Number = pgtype.Int8{Int64: n, Valid: true}
	}
	if f.Tenant != nil {
		p.Tenant = pgtype.UUID{Bytes: *f.Tenant, Valid: true}
	}
	if f.Kind != "" {
		if !validKind(f.Kind) {
			return refuse(problem.VAL4000, "unknown kind %q", f.Kind)
		}
		p.Kind = store.NullApplicationsKind{ApplicationsKind: store.ApplicationsKind(f.Kind), Valid: true}
	}
	if f.Network != "" {
		p.Network = pgtype.Text{String: f.Network, Valid: true}
	}
	if f.State != "" {
		if !slices.Contains(domain.States, f.State) {
			return refuse(problem.VAL4000, "unknown state %q", f.State)
		}
		p.State = store.NullApplicationsItemState{ApplicationsItemState: store.ApplicationsItemState(f.State), Valid: true}
	}
	return nil
}

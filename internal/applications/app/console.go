package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	vasdb "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/db"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Expiry is a network's operator expiry date on its ticket.
type Expiry struct {
	Network           string
	ExpiresOn         time.Time // a date
	RenewalNotifiedAt *time.Time
}

// Renewal is a live network due for renewal with its operator.
type Renewal struct {
	ApplicationID uuid.UUID
	ItemID        uuid.UUID
	TenantID      uuid.UUID
	Reference     string
	Kind          domain.Kind
	Network       string
	Label         string
	State         domain.State
	ExpiresOn     time.Time
	DueAt         time.Time
}

// RenewalPage is one page of renewals.
type RenewalPage struct {
	Renewals   []Renewal
	NextCursor string
}

// BulkItem is one network a bulk update moves.
type BulkItem struct {
	Application  uuid.UUID
	Network      string
	Option       *OptionInput // start_applying
	MNOReference string       // set_mno_reference
}

// BulkRequest is one of staff's steps on up to 100 networks.
type BulkRequest struct {
	Action string
	Reason string
	Items  []BulkItem
}

// BulkResult is a network as a bulk update left it.
type BulkResult struct {
	Application uuid.UUID
	Reference   string
	Network     string
	State       domain.State
}

// bulkLocked, for tests only, runs after Bulk locks each application.
var bulkLocked atomic.Pointer[func(uuid.UUID)]

// SetBulkHook sets bulkLocked (nil clears it): tests use it to hold one
// bulk update while another runs.
func SetBulkHook(f func(uuid.UUID)) {
	if f == nil {
		bulkLocked.Store(nil)
		return
	}
	bulkLocked.Store(&f)
}

// maxBulk is how many networks one bulk update moves.
const maxBulk = 100

// notRenewed is an expiry's reason when the sweep ends it.
const notRenewed = "Not renewed with the operator by its expiry date."

// --- staff's steps, shared by the single calls and Bulk ---

func (m *mover) startSourcing(ctx context.Context, i int, st Staff) error {
	return m.move(ctx, i, domain.EventStartSourcing, domain.ActorStaff, st.User, nil)
}

// startApplying files a sender ID with the operator, recording its one
// option (the name and its fees) as chosen.
func (m *mover) startApplying(ctx context.Context, i int, st Staff, opt OptionInput) error {
	if err := m.decide(i, domain.EventStartApplying, domain.ActorStaff); err != nil {
		return err
	}
	if err := checkOptions(domain.Kind(m.app.Kind), []OptionInput{opt}); err != nil {
		return err
	}
	ids, err := m.offer(ctx, i, []OptionInput{opt}, st.User)
	if err != nil {
		return err
	}
	if err := m.choose(ctx, i, ids[0]); err != nil {
		return err
	}
	return m.move(ctx, i, domain.EventStartApplying, domain.ActorStaff, st.User, nil)
}

func (m *mover) setMNOReference(ctx context.Context, i int, ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" || utf8.RuneCountInString(ref) > maxMNOReference {
		return refuse(problem.VAL4000, "an operator's reference is 1 to %d characters", maxMNOReference)
	}
	if _, err := m.q.SetMNOReference(ctx, store.SetMNOReferenceParams{MnoReference: ref, ID: m.items[i].ID}); err != nil {
		return fmt.Errorf("app: recording the reference: %w", err)
	}
	return nil
}

// approve: the operator approved it. With a setup fee, billing invoices
// it (RunPayments); with none, it's active at once (data model §13).
func (m *mover) approve(ctx context.Context, i int, st Staff) error {
	if err := m.decide(i, domain.EventApprove, domain.ActorStaff); err != nil {
		return err
	}
	if err := m.checklistDone(ctx); err != nil {
		return err
	}
	if err := m.move(ctx, i, domain.EventApprove, domain.ActorStaff, st.User, nil); err != nil {
		return err
	}
	opt, err := m.q.GetOption(ctx, uuid.UUID(m.items[i].ChosenOptionID.Bytes))
	if err != nil {
		return fmt.Errorf("app: reading the chosen option: %w", err)
	}
	if opt.SetupFeeMinor == 0 {
		return m.activate(ctx, i)
	}
	return nil
}

// checklistDone refuses an approval while any document the kind needs
// isn't verified (task 10.7b, OQ-56).
func (m *mover) checklistDone(ctx context.Context) error {
	tk, err := m.q.GetTicketByApplication(ctx, m.app.ID)
	if err != nil {
		return fmt.Errorf("app: reading the ticket: %w", err)
	}
	checks, err := m.q.ListChecks(ctx, tk.ID)
	if err != nil {
		return fmt.Errorf("app: reading the checklist: %w", err)
	}
	verified := map[string]bool{}
	for _, c := range checks {
		verified[c.DocumentType] = c.Verified
	}
	if left := domain.ChecklistLeft(m.docs, verified); len(left) > 0 {
		return refuse(problem.VAL4035, "the checklist isn't done: %s not verified", strings.Join(left, ", "))
	}
	return nil
}

// reject: the operator or VASPRO refused it; its options go back.
func (m *mover) reject(ctx context.Context, i int, st Staff, reason string) error {
	reason, err := checkReason(reason, "a rejection")
	if err != nil {
		return err
	}
	if err := m.decide(i, domain.EventReject, domain.ActorStaff); err != nil {
		return err
	}
	if _, err := m.q.ReleaseOptions(ctx, m.items[i].ID); err != nil {
		return fmt.Errorf("app: releasing the options: %w", err)
	}
	return m.move(ctx, i, domain.EventReject, domain.ActorStaff, st.User, &reason)
}

// suspend: staff suspend a live network for misuse; billing still bills
// it (OQ-47).
func (m *mover) suspend(ctx context.Context, i int, st Staff, reason string) error {
	reason, err := checkReason(reason, "a suspension")
	if err != nil {
		return err
	}
	return m.move(ctx, i, domain.EventSuspend, domain.ActorStaff, st.User, &reason)
}

// reactivate: staff lift a suspension staff made; billing's is billing's
// to lift once its invoice is paid (OQ-56).
func (m *mover) reactivate(ctx context.Context, i int, st Staff) error {
	if err := m.decide(i, domain.EventReactivate, domain.ActorStaff); err != nil {
		return err
	}
	by, err := m.suspendedBy(ctx, i)
	if err != nil {
		return err
	}
	if by != domain.ActorStaff {
		return refuse(problem.VAL4035, "%s was suspended for an unpaid invoice; it's reactivated once that's paid", m.items[i].Network)
	}
	return m.move(ctx, i, domain.EventReactivate, domain.ActorStaff, st.User, nil)
}

// suspendedBy is who made items[i]'s latest suspension.
func (m *mover) suspendedBy(ctx context.Context, i int) (domain.Actor, error) {
	c, err := m.q.LastChangeTo(ctx, store.LastChangeToParams{ItemID: m.items[i].ID, ToState: store.ApplicationsItemStateSuspended})
	if err != nil {
		return "", fmt.Errorf("app: reading the suspension: %w", err)
	}
	return domain.Actor(c.Actor), nil
}

// expire ends a live or suspended network; a live one's billable asset is
// released on releasedOn (billable_asset.released, once: the move is).
func (m *mover) expire(ctx context.Context, i int, actor domain.Actor, by uuid.UUID, reason string, releasedOn time.Time) error {
	if err := m.move(ctx, i, domain.EventExpire, actor, by, &reason); err != nil {
		return err
	}
	if m.app.Environment != EnvLive {
		return nil
	}
	it := m.items[i]
	data := map[string]any{"tenant_id": it.TenantID, "asset_type": "application_item", "source_id": it.ID,
		"released_on": releasedOn.Format(time.DateOnly)}
	env, err := events.New(newID(), "billable_asset.released", 1, it.TenantID, m.now, "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, m.tx, "application_item", it.ID, env)
}

func checkReason(reason, what string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxReason {
		return "", refuse(problem.VAL4000, "%s needs a reason of 1 to %d characters", what, maxReason)
	}
	return reason, nil
}

// --- single calls ---

// Suspend: staff suspend a live network for misuse, with a reason the
// client is told. A fresh step-up is required.
func (s *Service) Suspend(ctx context.Context, st Staff, app uuid.UUID, network, reason string) (Ticket, error) {
	return s.staffDo(ctx, st, app, true, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.suspend(ctx, i, st, reason)
	})
}

// Reactivate lifts a suspension staff made.
func (s *Service) Reactivate(ctx context.Context, st Staff, app uuid.UUID, network string) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		return m.reactivate(ctx, i, st)
	})
}

// Expire ends a live or suspended network today, with a reason the client
// is told; billing stops billing it after today. A fresh step-up is
// required.
func (s *Service) Expire(ctx context.Context, st Staff, app uuid.UUID, network, reason string) (Ticket, error) {
	return s.staffDo(ctx, st, app, true, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		reason, err := checkReason(reason, "an expiry")
		if err != nil {
			return err
		}
		return m.expire(ctx, i, domain.ActorStaff, st.User, reason, domain.Today(m.now, m.loc))
	})
}

// SetOperatorExpiry records when the operator's registration of a live or
// suspended network ends; a new date is a renewal, due notice again.
func (s *Service) SetOperatorExpiry(ctx context.Context, st Staff, app uuid.UUID, network string, on time.Time) (Ticket, error) {
	return s.staffDo(ctx, st, app, false, func(ctx context.Context, m *mover) error {
		i, err := m.itemIndex(network)
		if err != nil {
			return err
		}
		if on.Before(domain.Today(m.now, m.loc)) {
			return refuse(problem.VAL4000, "an expiry date is today or later")
		}
		st := domain.State(m.items[i].State)
		if st != domain.StateActive && st != domain.StateSuspended {
			return refuse(problem.VAL4035, "only an active or suspended network has an operator expiry date; %s is %s", network, st)
		}
		y, mo, d := on.Date()
		moved, err := m.q.SetOperatorExpiry(ctx, store.SetOperatorExpiryParams{
			ExpiresOn: pgtype.Date{Time: time.Date(y, mo, d, 0, 0, 0, 0, time.UTC), Valid: true}, ID: m.items[i].ID})
		if err != nil {
			return fmt.Errorf("app: recording the expiry date: %w", err)
		}
		m.items[i] = moved
		return nil
	})
}

// --- renewals and expiry ---

// renewalDue is application.renewal_due's data
// (docs/events/application.renewal_due.schema.json).
type renewalDue struct {
	TenantID      uuid.UUID `json:"tenant_id"`
	ApplicationID uuid.UUID `json:"application_id"`
	ItemID        uuid.UUID `json:"item_id"`
	Reference     string    `json:"reference"`
	Kind          string    `json:"kind"`
	Network       string    `json:"network"`
	Label         string    `json:"label"`
	ExpiresOn     string    `json:"expires_on"`
	DueAt         time.Time `json:"due_at"`
}

// RunRenewals gives live networks their renewal notice once it falls due
// (application.renewal_due, once per expiry date: staff only, OQ-56), and
// expires those unrenewed at their date, releasing their billable asset
// once. Found across clients, then each under its application's lock in
// its client's transaction.
func (s *Service) RunRenewals(ctx context.Context) (due, expired int, err error) {
	now := s.Clock.Now().UTC()
	notice := 0
	for _, p := range s.Packs {
		if p.Applications != nil && p.Applications.RenewalNoticeDays > notice {
			notice = p.Applications.RenewalNoticeDays
		}
	}
	// A day's margin either side: each item is then judged in its own zone.
	soon := now.AddDate(0, 0, notice+1).Format(time.DateOnly)
	today := now.AddDate(0, 0, 1).Format(time.DateOnly)
	var dues []store.ListRenewalsDueRow
	var ends []store.ListExpiriesDueRow
	err = s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if dues, err = q.ListRenewalsDue(ctx, store.ListRenewalsDueParams{Horizon: date(soon), Max: sweepBatch}); err != nil {
			return err
		}
		ends, err = q.ListExpiriesDue(ctx, store.ListExpiriesDueParams{Horizon: date(today), Max: sweepBatch})
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("app: finding renewals: %w", err)
	}
	for _, d := range ends {
		ok, err := s.renewalStep(ctx, d.TenantID, d.ApplicationID, d.ID, now, true)
		if err != nil {
			return due, expired, err
		}
		if ok {
			expired++
		}
	}
	for _, d := range dues {
		ok, err := s.renewalStep(ctx, d.TenantID, d.ApplicationID, d.ID, now, false)
		if err != nil {
			return due, expired, err
		}
		if ok {
			due++
		}
	}
	return due, expired, nil
}

func date(s string) pgtype.Date {
	t, _ := time.Parse(time.DateOnly, s)
	return pgtype.Date{Time: t, Valid: true}
}

// renewalStep expires (expire) or gives notice for one item, if it's still
// due once its application is locked.
func (s *Service) renewalStep(ctx context.Context, tenant, app, itemID uuid.UUID, now time.Time, expire bool) (bool, error) {
	done := false
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, Caller{}, app)
		if err != nil {
			return err
		}
		ref, err := reference(ctx, q, app)
		if err != nil {
			return err
		}
		m := s.newMover(tx, q, row, items, ref, now)
		i := slices.IndexFunc(items, func(it store.ApplicationsApplicationItem) bool { return it.ID == itemID })
		if i < 0 || row.Environment != EnvLive || !items[i].OperatorExpiresOn.Valid {
			return nil
		}
		it := items[i]
		if st := domain.State(it.State); st != domain.StateActive && st != domain.StateSuspended {
			return nil // ended since it was found
		}
		on := it.OperatorExpiresOn.Time
		if expire {
			if now.Before(domain.ExpiresAt(on, m.loc)) {
				return nil
			}
			done = true
			return m.expire(ctx, i, domain.ActorSystem, uuid.Nil, notRenewed, on)
		}
		p := s.Packs[row.CountryCode]
		if p == nil || p.Applications == nil || it.RenewalNotifiedAt.Valid {
			return nil
		}
		dueAt := domain.RenewalDueAt(on, p.Applications.RenewalNoticeDays, m.loc)
		if now.Before(dueAt) {
			return nil
		}
		if _, err := q.MarkRenewalNotified(ctx, store.MarkRenewalNotifiedParams{At: now, ID: it.ID, ExpiresOn: it.OperatorExpiresOn}); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("app: recording the renewal notice: %w", err)
		}
		data := renewalDue{TenantID: tenant, ApplicationID: app, ItemID: it.ID, Kind: string(row.Kind), Network: it.Network,
			ExpiresOn: on.Format(time.DateOnly), DueAt: dueAt}
		if ref != nil {
			data.Reference = *ref
		}
		if it.Label.Valid {
			data.Label = it.Label.String
		}
		env, err := events.New(newID(), "application.renewal_due", 1, tenant, now, "", data)
		if err != nil {
			return fmt.Errorf("app: building the event: %w", err)
		}
		if err := outbox.Write(ctx, tx, "application_item", it.ID, env); err != nil {
			return err
		}
		s.Logger.InfoContext(ctx, "applications: a renewal is due", "tenant_id", tenant, "application_id", app,
			"network", it.Network, "expires_on", data.ExpiresOn)
		done = true
		return nil
	})
	return done, err
}

// Renewals is staff's list of live networks due for renewal and not yet
// renewed or expired, soonest expiry first.
func (s *Service) Renewals(ctx context.Context, st Staff, cur string, limit int) (RenewalPage, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return RenewalPage{}, err
	}
	if limit == 0 {
		limit = defaultPageSize
	}
	if limit < 1 || limit > maxPageSize {
		return RenewalPage{}, refuse(problem.VAL4000, "limit is 1 to %d", maxPageSize)
	}
	p := store.ListRenewalsParams{Max: int32(limit + 1)} //nolint:gosec // limit is 1 to 100
	if cur != "" {
		at, id, err := parseCursor(cur)
		if err != nil {
			return RenewalPage{}, refuse(problem.VAL4000, "the cursor isn't one this list gave")
		}
		p.AfterOn = pgtype.Date{Time: at.UTC(), Valid: true}
		p.AfterID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var page RenewalPage
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListRenewals(ctx, p)
		if err != nil {
			return fmt.Errorf("app: reading renewals: %w", err)
		}
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1]
			page.NextCursor = cursor(last.OperatorExpiresOn.Time, last.ID)
		}
		for _, r := range rows {
			page.Renewals = append(page.Renewals, Renewal{ApplicationID: r.ApplicationID, ItemID: r.ID, TenantID: r.TenantID,
				Reference: domain.Reference(r.TicketNumber), Kind: domain.Kind(r.Kind), Network: r.Network, Label: r.Label.String,
				State: domain.State(r.State), ExpiresOn: r.OperatorExpiresOn.Time, DueAt: r.RenewalNotifiedAt.Time})
		}
		return nil
	})
	return page, err
}

// --- bulk ---

// bulkActions are the steps a bulk update may take, and whether each
// needs a fresh step-up and a reason.
var bulkActions = map[string]struct{ stepUp bool }{
	"start_sourcing": {}, "start_applying": {}, "approve": {}, "reject": {true}, "suspend": {true},
	"reactivate": {}, "expire": {true}, "set_mno_reference": {},
}

// checkBulk refuses a bulk request that can't run, before anything is
// read.
func checkBulk(req BulkRequest) error {
	how, ok := bulkActions[req.Action]
	switch {
	case !ok:
		return refuse(problem.VAL4000, "unknown action %q", req.Action)
	case len(req.Items) == 0 || len(req.Items) > maxBulk:
		return refuse(problem.VAL4000, "a bulk update moves 1 to %d networks", maxBulk)
	case how.stepUp:
		if _, err := checkReason(req.Reason, req.Action); err != nil {
			return err
		}
	}
	seen := map[[2]string]bool{}
	for _, it := range req.Items {
		k := [2]string{it.Application.String(), it.Network}
		if seen[k] {
			return refuse(problem.VAL4000, "%s %s is named twice", it.Application, it.Network)
		}
		seen[k] = true
		if (it.Option != nil) != (req.Action == "start_applying") {
			return refuse(problem.VAL4000, "an option goes with start_applying, on every network")
		}
		if (it.MNOReference != "") != (req.Action == "set_mno_reference") {
			return refuse(problem.VAL4000, "an operator's reference goes with set_mno_reference, on every network")
		}
	}
	return nil
}

// step is req's action on items[i].
func (m *mover) bulkStep(ctx context.Context, i int, st Staff, op bulkOp) error {
	it := op.item
	switch op.action {
	case "start_sourcing":
		return m.startSourcing(ctx, i, st)
	case "start_applying":
		return m.startApplying(ctx, i, st, *it.Option)
	case "approve":
		return m.approve(ctx, i, st)
	case "reject":
		return m.reject(ctx, i, st, op.reason)
	case "suspend":
		return m.suspend(ctx, i, st, op.reason)
	case "reactivate":
		return m.reactivate(ctx, i, st)
	case "expire":
		reason, err := checkReason(op.reason, "an expiry")
		if err != nil {
			return err
		}
		return m.expire(ctx, i, domain.ActorStaff, st.User, reason, domain.Today(m.now, m.loc))
	case "set_mno_reference":
		return m.setMNOReference(ctx, i, it.MNOReference)
	}
	return refuse(problem.VAL4000, "unknown action %q", op.action)
}

// Bulk takes one of staff's steps on up to 100 networks across
// applications and accounts, all or nothing (OQ-56): in one transaction,
// each account's rows under its own row-level security (db.SwitchTenant),
// applications locked in ID order so two bulk updates never deadlock.
// Any refusal rolls everything back, naming every refused network.
func (s *Service) Bulk(ctx context.Context, st Staff, req BulkRequest) ([]BulkResult, error) {
	if err := s.requireStaff(ctx, st); err != nil {
		return nil, err
	}
	if err := checkBulk(req); err != nil {
		return nil, err
	}
	if bulkActions[req.Action].stepUp {
		if err := s.requireStepUp(ctx, st); err != nil {
			return nil, err
		}
	}
	ops := make([]bulkOp, len(req.Items))
	for i, it := range req.Items {
		ops[i] = bulkOp{item: it, action: req.Action, reason: req.Reason}
	}
	return s.applyOps(ctx, st, ops, nil)
}

// bulkOp is one step on one network.
type bulkOp struct {
	item   BulkItem
	action string
	reason string
}

// applyOps takes each op in one transaction across accounts, all or
// nothing: applications locked in ID order (two never deadlock), each
// account's rows under its own row-level security (db.SwitchTenant), each
// op in a savepoint so every refusal is collected, the database's
// deferred history check run before switching accounts (it reads under
// RLS). Any refusal rolls everything back, naming every refused network.
// then, if set, runs last in the same transaction. The results are each
// network's state after its last op.
func (s *Service) applyOps(ctx context.Context, st Staff, ops []bulkOp, then func(ctx context.Context, q *store.Queries) error) ([]BulkResult, error) {
	apps := map[uuid.UUID][]bulkOp{}
	for _, op := range ops {
		apps[op.item.Application] = append(apps[op.item.Application], op)
	}
	ids := make([]uuid.UUID, 0, len(apps))
	for id := range apps {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })

	var refused []string
	badInput := false
	tenants := map[uuid.UUID]uuid.UUID{}
	err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListApplicationsByID(ctx, ids)
		if err != nil {
			return fmt.Errorf("app: finding the applications: %w", err)
		}
		for _, r := range rows {
			if r.Environment == EnvLive {
				tenants[r.ID] = r.TenantID
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var known []uuid.UUID
	for _, id := range ids {
		if _, ok := tenants[id]; ok {
			known = append(known, id)
			continue
		}
		badInput = true
		refused = append(refused, fmt.Sprintf("%s: no such live application", id))
	}
	if len(known) == 0 {
		return nil, bulkRefusal(refused, badInput)
	}

	var out []BulkResult
	err = s.Pool.WithTenantTx(ctx, tenants[known[0]], func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		for _, id := range known {
			if err := vasdb.SwitchTenant(ctx, tx, tenants[id]); err != nil {
				return err
			}
			row, items, err := lockApplication(ctx, q, Caller{}, id)
			if err != nil {
				return err
			}
			if h := bulkLocked.Load(); h != nil {
				(*h)(id)
			}
			ref, err := reference(ctx, q, id)
			if err != nil {
				return err
			}
			name := id.String()
			if ref != nil {
				name = *ref
			}
			m := s.newMover(tx, q, row, items, ref, s.Clock.Now().UTC())
			last := map[string]int{}
			for _, op := range apps[id] {
				i := indexOfNetwork(m.items, op.item.Network)
				if i < 0 {
					badInput = true
					refused = append(refused, fmt.Sprintf("%s %s: the application isn't for it", name, op.item.Network))
					continue
				}
				if _, err := tx.Exec(ctx, "SAVEPOINT bulk_item"); err != nil {
					return err
				}
				err := m.bulkStep(ctx, i, st, op)
				var p *problem.Problem
				switch {
				case errors.As(err, &p):
					if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT bulk_item"); err != nil {
						return err
					}
					badInput = badInput || p.Code == problem.VAL4000
					refused = append(refused, fmt.Sprintf("%s %s: %s", name, op.item.Network, p.Detail))
					continue
				case err != nil:
					return err
				}
				res := BulkResult{Application: id, Reference: name, Network: op.item.Network, State: domain.State(m.items[i].State)}
				if j, ok := last[op.item.Network]; ok {
					out[j] = res
				} else {
					last[op.item.Network] = len(out)
					out = append(out, res)
				}
			}
			// The database's deferred checks (an item's move needs its
			// history) read under row-level security, so they run now,
			// while this account is set, not at commit under the last one.
			if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
				return fmt.Errorf("app: checking %s's moves: %w", name, err)
			}
			if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
				return err
			}
		}
		if len(refused) > 0 {
			return bulkRefusal(refused, badInput)
		}
		if then != nil {
			return then(ctx, q)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// bulkRefusal names every refused network: VAL-4000 if any was asked
// wrongly, else VAL-4035 (a state's refusal).
func bulkRefusal(refused []string, badInput bool) error {
	code := problem.VAL4035
	if badInput {
		code = problem.VAL4000
	}
	return refuse(code, "nothing moved; %d refused: %s", len(refused), strings.Join(refused, "; "))
}

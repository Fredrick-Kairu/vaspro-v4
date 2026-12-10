package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

const (
	defaultPageSize = 50
	maxPageSize     = 100
	maxReason       = 500
)

// authorize checks the caller may work in tenant: an API client only in
// its own account (its scopes are the gateway's check), a dashboard user
// by accounts' answer for perm, asked on every call.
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
	err := s.Accounts.CheckTenantAccess(ctx, c.User, tenant, perm)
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

// describe is the account and its country's applications rules (nil when
// the country takes none).
func (s *Service) describe(ctx context.Context, tenant uuid.UUID) (adapters.Tenant, *packs.Applications, error) {
	t, err := s.Accounts.DescribeTenant(ctx, tenant)
	if errors.Is(err, adapters.ErrNoTenant) {
		return adapters.Tenant{}, nil, ErrNotFound
	}
	if err != nil {
		return adapters.Tenant{}, nil, fmt.Errorf("app: describing the account: %w", err)
	}
	var rules *packs.Applications
	if p, ok := s.Packs[t.CountryCode]; ok {
		rules = p.Applications
	}
	return t, rules, nil
}

// formFor is a kind's form in a country's rules.
func formFor(rules *packs.Applications, kind domain.Kind) (domain.Form, bool) {
	if rules == nil {
		return domain.Form{}, false
	}
	k, ok := rules.Kind(string(kind))
	if !ok {
		return domain.Form{}, false
	}
	return domain.Form{Networks: k.Networks, RequiredDocuments: k.RequiredDocuments}, true
}

// Form is what an application of kind needs in the account's country; a
// kind the country doesn't offer is ErrNotFound.
func (s *Service) Form(ctx context.Context, c Caller, tenant uuid.UUID, kind domain.Kind) (FormView, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return FormView{}, err
	}
	t, rules, err := s.describe(ctx, tenant)
	if err != nil {
		return FormView{}, err
	}
	form, ok := formFor(rules, kind)
	if !ok {
		return FormView{}, ErrNotFound
	}
	return FormView{Kind: kind, CountryCode: t.CountryCode, Form: form, PaymentWindowDays: rules.PaymentWindowDays}, nil
}

// Create drafts an application: one item per network, all in draft.
func (s *Service) Create(ctx context.Context, c Caller, tenant uuid.UUID, req NewApplication) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Application{}, err
	}
	env := req.Environment
	switch {
	case c.IsClient():
		env = c.Environment
	case env == "":
		env = EnvLive
	case env != EnvLive && env != EnvSandbox:
		return Application{}, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	t, rules, err := s.describe(ctx, tenant)
	if err != nil {
		return Application{}, err
	}
	form, ok := formFor(rules, req.Kind)
	if !ok {
		return Application{}, refuse(problem.VAL4000, "%s applications aren't offered in %s", req.Kind, t.CountryCode)
	}
	d, err := domain.CheckDraft(req.Draft, form)
	if err != nil {
		return Application{}, refuse(problem.VAL4000, "%s", strings.TrimPrefix(err.Error(), domain.ErrInvalidDraft.Error()+": "))
	}
	now := s.Clock.Now().UTC()
	var out Application
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.CreateApplication(ctx, store.CreateApplicationParams{
			ID: newID(), TenantID: tenant, Environment: env, Kind: store.ApplicationsKind(d.Kind),
			CountryCode: t.CountryCode, Currency: t.Currency, Name: text(d.Name), Preference: text(d.Preference),
			Purpose: d.Purpose, DocumentIds: d.DocumentIDs, CreatedBy: c.actorID(), CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("app: creating the application: %w", err)
		}
		for _, n := range d.Networks {
			if _, err := q.CreateItem(ctx, store.CreateItemParams{ID: newID(), TenantID: tenant, ApplicationID: row.ID, Network: n, StateChangedAt: now}); err != nil {
				return fmt.Errorf("app: creating its %s item: %w", n, err)
			}
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// Get reads one application the caller may see.
func (s *Service) Get(ctx context.Context, c Caller, tenant, id uuid.UUID) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return Application{}, err
	}
	var out Application
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.GetApplication(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(row.Environment)) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("app: reading the application: %w", err)
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// List reads a page of the account's applications, newest first.
func (s *Service) List(ctx context.Context, c Caller, tenant uuid.UUID, f ListFilter) (Page, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return Page{}, err
	}
	p := store.ListApplicationsParams{}
	switch {
	case c.IsClient():
		p.Environment = pgtype.Text{String: c.Environment, Valid: true}
	case f.Environment == EnvLive || f.Environment == EnvSandbox:
		p.Environment = pgtype.Text{String: f.Environment, Valid: true}
	case f.Environment != "":
		return Page{}, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	if f.Kind != "" {
		if !validKind(f.Kind) {
			return Page{}, refuse(problem.VAL4000, "unknown kind %q", f.Kind)
		}
		p.Kind = store.NullApplicationsKind{ApplicationsKind: store.ApplicationsKind(f.Kind), Valid: true}
	}
	limit := f.Limit
	if limit == 0 {
		limit = defaultPageSize
	}
	if limit < 1 || limit > maxPageSize {
		return Page{}, refuse(problem.VAL4000, "limit is 1 to %d", maxPageSize)
	}
	p.Max = int32(limit + 1) //nolint:gosec // limit is 1 to 100
	if f.Cursor != "" {
		at, id, err := parseCursor(f.Cursor)
		if err != nil {
			return Page{}, refuse(problem.VAL4000, "the cursor isn't one this list gave")
		}
		p.AfterCreatedAt = pgtype.Timestamptz{Time: at, Valid: true}
		p.AfterID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var page Page
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rows, err := q.ListApplications(ctx, p)
		if err != nil {
			return fmt.Errorf("app: listing applications: %w", err)
		}
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1]
			page.NextCursor = cursor(last.CreatedAt, last.ID)
		}
		page.Applications, err = loadMany(ctx, q, rows)
		return err
	})
	return page, err
}

// Update changes a draft's name, preference, purpose or documents.
func (s *Service) Update(ctx context.Context, c Caller, tenant, id uuid.UUID, patch Patch) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Application{}, err
	}
	var out Application
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, c, id)
		if err != nil {
			return err
		}
		if row.SubmittedAt.Valid || anyMoved(items) {
			return refuse(problem.VAL4035, "only a draft can be changed")
		}
		d := draftOf(row, items)
		if patch.Name != nil {
			d.Name = patch.Name
		}
		if patch.Preference != nil {
			d.Preference = patch.Preference
		}
		if patch.Purpose != nil {
			d.Purpose = *patch.Purpose
		}
		if patch.DocumentIDs != nil {
			d.DocumentIDs = *patch.DocumentIDs
		}
		form, ok := formFor(s.rulesFor(row.CountryCode), d.Kind)
		if !ok {
			return refuse(problem.VAL4000, "%s applications aren't offered in %s any more", d.Kind, row.CountryCode)
		}
		d, err = domain.CheckDraft(d, form)
		if err != nil {
			return refuse(problem.VAL4000, "%s", strings.TrimPrefix(err.Error(), domain.ErrInvalidDraft.Error()+": "))
		}
		row, err = q.UpdateDraft(ctx, store.UpdateDraftParams{Name: text(d.Name), Preference: text(d.Preference), Purpose: d.Purpose,
			DocumentIds: d.DocumentIDs, At: s.Clock.Now().UTC(), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4035, "only a draft can be changed")
		}
		if err != nil {
			return fmt.Errorf("app: updating the draft: %w", err)
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// Submit sends a draft to VASPRO's team: its ticket opens, and every
// network moves to submitted. A live application needs the account on
// Business or above and the form's documents; a sandbox one neither.
func (s *Service) Submit(ctx context.Context, c Caller, tenant, id uuid.UUID) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Application{}, err
	}
	before, err := s.Get(ctx, c, tenant, id)
	if err != nil {
		return Application{}, err
	}
	if before.SubmittedAt != nil {
		return Application{}, refuse(problem.VAL4035, "it's submitted already")
	}
	if before.Environment == EnvLive {
		if err := s.checkLiveSubmission(ctx, tenant, before); err != nil {
			return Application{}, err
		}
	}
	now := s.Clock.Now().UTC()
	var out Application
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, c, id)
		if err != nil {
			return err
		}
		if row.SubmittedAt.Valid {
			return refuse(problem.VAL4035, "it's submitted already")
		}
		ticket, err := q.OpenTicket(ctx, store.OpenTicketParams{ID: newID(), TenantID: tenant, ApplicationID: id, OpenedAt: now})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(problem.VAL4035, "it's submitted already")
		}
		if err != nil {
			return fmt.Errorf("app: opening the ticket: %w", err)
		}
		if row, err = q.MarkApplicationSubmitted(ctx, store.MarkApplicationSubmittedParams{At: now, ID: id}); err != nil {
			return fmt.Errorf("app: marking it submitted: %w", err)
		}
		ref := domain.Reference(ticket.Number)
		m := s.newMover(tx, q, row, items, &ref, now)
		for i := range items {
			if err := m.move(ctx, i, domain.EventSubmit, domain.ActorClient, c.actorID(), nil); err != nil {
				return err
			}
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// checkLiveSubmission is the tier and the documents a live application
// needs (data model §13).
func (s *Service) checkLiveSubmission(ctx context.Context, tenant uuid.UUID, a Application) error {
	t, rules, err := s.describe(ctx, tenant)
	if err != nil {
		return err
	}
	if !domain.MayApply(t.Tier) {
		return refuse(problem.KYC4020, "applying for your own %s needs the Business tier or above; the account is on %s", a.Kind, t.Tier)
	}
	form, ok := formFor(rules, a.Kind)
	if !ok {
		return refuse(problem.VAL4000, "%s applications aren't offered in %s any more", a.Kind, a.CountryCode)
	}
	docs, err := s.Accounts.ListDocuments(ctx, tenant, a.DocumentIDs)
	if err != nil {
		return fmt.Errorf("app: checking the documents: %w", err)
	}
	have := make([]domain.DocumentStatus, len(docs))
	for i, d := range docs {
		have[i] = domain.DocumentStatus{Type: d.Type, Status: d.Status}
	}
	if missing := domain.MissingDocuments(form.RequiredDocuments, have); len(missing) > 0 {
		return refuse(problem.VAL4000, "missing documents (none received or accepted): %s", strings.Join(missing, ", "))
	}
	return nil
}

// Withdraw withdraws the networks named, or every network still before
// payment; withdrawn is final.
func (s *Service) Withdraw(ctx context.Context, c Caller, tenant, id uuid.UUID, networks []string, reason string) (Application, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Application{}, err
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > maxReason {
		return Application{}, refuse(problem.VAL4000, "a reason is at most %d characters", maxReason)
	}
	var why *string
	if reason != "" {
		why = &reason
	}
	if err := s.clearAwaitingInvoices(ctx, c, tenant, id, networks); err != nil {
		return Application{}, err
	}
	now := s.Clock.Now().UTC()
	var out Application
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, items, err := lockApplication(ctx, q, c, id)
		if err != nil {
			return err
		}
		chosen, err := withdrawable(row, items, networks)
		if err != nil {
			return err
		}
		ref, err := reference(ctx, q, id)
		if err != nil {
			return err
		}
		m := s.newMover(tx, q, row, items, ref, now)
		for _, i := range chosen {
			if err := m.move(ctx, i, domain.EventWithdraw, domain.ActorClient, c.actorID(), why); err != nil {
				return err
			}
		}
		out, err = load(ctx, q, row)
		return err
	})
	return out, err
}

// withdrawable picks the items to withdraw: those named, each of which
// must allow it, or every one that does.
func withdrawable(row store.ApplicationsApplication, items []store.ApplicationsApplicationItem, networks []string) ([]int, error) {
	may := func(it store.ApplicationsApplicationItem) bool {
		_, err := domain.Decide(domain.Move{From: domain.State(it.State), Event: domain.EventWithdraw, Actor: domain.ActorClient,
			Kind: domain.Kind(row.Kind), Sandbox: row.Environment == EnvSandbox})
		return err == nil
	}
	var chosen []int
	if len(networks) == 0 {
		for i, it := range items {
			if may(it) {
				chosen = append(chosen, i)
			}
		}
		if len(chosen) == 0 {
			return nil, refuse(problem.VAL4035, "no network is left to withdraw")
		}
		return chosen, nil
	}
	for _, n := range networks {
		i := indexOfNetwork(items, n)
		if i < 0 {
			return nil, refuse(problem.VAL4000, "the application isn't for %s", n)
		}
		if !may(items[i]) {
			return nil, refuse(problem.VAL4035, "%s is %s and can't be withdrawn", n, items[i].State)
		}
		if !containsInt(chosen, i) {
			chosen = append(chosen, i)
		}
	}
	return chosen, nil
}

func (s *Service) rulesFor(country string) *packs.Applications {
	if p, ok := s.Packs[country]; ok {
		return p.Applications
	}
	return nil
}

// lockApplication reads an application the caller may see, locked, with
// its items.
func lockApplication(ctx context.Context, q *store.Queries, c Caller, id uuid.UUID) (store.ApplicationsApplication, []store.ApplicationsApplicationItem, error) {
	row, err := q.GetApplicationForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(row.Environment)) {
		return row, nil, ErrNotFound
	}
	if err != nil {
		return row, nil, fmt.Errorf("app: reading the application: %w", err)
	}
	items, err := q.ListItems(ctx, id)
	if err != nil {
		return row, nil, fmt.Errorf("app: reading its items: %w", err)
	}
	return row, items, nil
}

func reference(ctx context.Context, q *store.Queries, id uuid.UUID) (*string, error) {
	t, err := q.GetTicketByApplication(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("app: reading the ticket: %w", err)
	}
	ref := domain.Reference(t.Number)
	return &ref, nil
}

func anyMoved(items []store.ApplicationsApplicationItem) bool {
	for _, it := range items {
		if it.State != store.ApplicationsItemStateDraft {
			return true
		}
	}
	return false
}

func draftOf(row store.ApplicationsApplication, items []store.ApplicationsApplicationItem) domain.Draft {
	d := domain.Draft{Kind: domain.Kind(row.Kind), Name: ptr(row.Name), Preference: ptr(row.Preference), Purpose: row.Purpose, DocumentIDs: row.DocumentIds}
	for _, it := range items {
		d.Networks = append(d.Networks, it.Network)
	}
	return d
}

func validKind(k domain.Kind) bool {
	for _, x := range domain.Kinds {
		if x == k {
			return true
		}
	}
	return false
}

func indexOfNetwork(items []store.ApplicationsApplicationItem, n string) int {
	for i, it := range items {
		if it.Network == n {
			return i
		}
	}
	return -1
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// cursor is a page's last (created_at, id), opaque to clients.
func cursor(at time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", at.UnixNano(), id)))
}

func parseCursor(s string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	nanos, idText, ok := strings.Cut(string(b), "|")
	if !ok {
		return time.Time{}, uuid.Nil, errors.New("app: malformed cursor")
	}
	var n int64
	if _, err := fmt.Sscan(nanos, &n); err != nil {
		return time.Time{}, uuid.Nil, err
	}
	id, err := uuid.Parse(idText)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	return time.Unix(0, n).UTC(), id, nil
}

// clearAwaitingInvoices: a network withdrawn while awaiting payment has
// its invoice cleared by billing first (OQ-54's credit note); one with a
// payment can't be withdrawn.
func (s *Service) clearAwaitingInvoices(ctx context.Context, c Caller, tenant, id uuid.UUID, networks []string) error {
	a, err := s.Get(ctx, c, tenant, id)
	if err != nil {
		return err
	}
	if a.Environment != EnvLive {
		return nil
	}
	var awaiting []uuid.UUID
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		items, err := store.New(tx).ListItems(ctx, id)
		if err != nil {
			return err
		}
		for _, it := range items {
			named := len(networks) == 0
			for _, n := range networks {
				named = named || n == it.Network
			}
			if named && it.State == store.ApplicationsItemStateApprovedAwaitingPayment && it.InvoiceID.Valid {
				awaiting = append(awaiting, it.ID)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, item := range awaiting {
		err := s.Billing.CreditSourceInvoice(ctx, tenant, sourceKey(item), "Withdrawn before payment")
		if errors.Is(err, adapters.ErrInvoicePaid) {
			return refuse(problem.VAL4035, "it's being paid for, so it can't be withdrawn")
		}
		if err != nil {
			return fmt.Errorf("app: clearing the invoice: %w", err)
		}
	}
	return nil
}

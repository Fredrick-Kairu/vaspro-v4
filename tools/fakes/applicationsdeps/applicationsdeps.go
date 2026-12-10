// Package applicationsdeps fakes applications' adapters
// (internal/applications/adapters) for tests: accounts' access checks,
// account details and documents.
package applicationsdeps

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
)

type member struct{ perms map[string]bool }

// Accounts fakes accounts: members with permissions, accounts' details
// and their documents. FailWith makes every call fail, as accounts down
// would.
type Accounts struct {
	mu        sync.Mutex
	members   map[[2]uuid.UUID]member
	tenants   map[uuid.UUID]adapters.Tenant
	documents map[uuid.UUID][]adapters.Document
	failWith  error
}

// NewAccounts is an Accounts with nobody in it.
func NewAccounts() *Accounts {
	return &Accounts{members: map[[2]uuid.UUID]member{}, tenants: map[uuid.UUID]adapters.Tenant{},
		documents: map[uuid.UUID][]adapters.Document{}}
}

// AddMember lets user work in tenant with the permissions given.
func (a *Accounts) AddMember(tenant, user uuid.UUID, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := member{perms: map[string]bool{}}
	for _, p := range perms {
		m.perms[p] = true
	}
	a.members[[2]uuid.UUID{tenant, user}] = m
}

// SetTenant sets an account's details.
func (a *Accounts) SetTenant(tenant uuid.UUID, t adapters.Tenant) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tenants[tenant] = t
}

// AddDocument gives tenant a document and returns its ID.
func (a *Accounts) AddDocument(tenant uuid.UUID, docType, status string) uuid.UUID {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := uuid.New()
	a.documents[tenant] = append(a.documents[tenant], adapters.Document{ID: id, Type: docType, Status: status})
	return id
}

// FailWith makes every call fail with err (nil restores).
func (a *Accounts) FailWith(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failWith = err
}

func (a *Accounts) CheckTenantAccess(_ context.Context, user, tenant uuid.UUID, perm string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failWith != nil {
		return a.failWith
	}
	m, ok := a.members[[2]uuid.UUID{tenant, user}]
	if !ok {
		return adapters.ErrNoTenantAccess
	}
	if !m.perms[perm] {
		return adapters.ErrPermissionDenied
	}
	return nil
}

func (a *Accounts) DescribeTenant(_ context.Context, tenant uuid.UUID) (adapters.Tenant, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failWith != nil {
		return adapters.Tenant{}, a.failWith
	}
	t, ok := a.tenants[tenant]
	if !ok {
		return adapters.Tenant{}, adapters.ErrNoTenant
	}
	return t, nil
}

// ListDocuments returns which of ids are tenant's, as accounts does.
func (a *Accounts) ListDocuments(_ context.Context, tenant uuid.UUID, ids []uuid.UUID) ([]adapters.Document, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failWith != nil {
		return nil, a.failWith
	}
	var out []adapters.Document
	for _, d := range a.documents[tenant] {
		if slices.Contains(ids, d.ID) {
			out = append(out, d)
		}
	}
	return out, nil
}

var _ adapters.Accounts = (*Accounts)(nil)

// Identity fakes identity's staff and step-up answers.
type Identity struct {
	mu        sync.Mutex
	staff     map[uuid.UUID]bool
	steppedUp map[[2]uuid.UUID]bool
	users     map[uuid.UUID]adapters.User
	failWith  error
}

// NewIdentity is an Identity with no staff and no users.
func NewIdentity() *Identity {
	return &Identity{staff: map[uuid.UUID]bool{}, steppedUp: map[[2]uuid.UUID]bool{}, users: map[uuid.UUID]adapters.User{}}
}

// AddUser gives user an email and name.
func (i *Identity) AddUser(user uuid.UUID, email, name string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.users[user] = adapters.User{Email: email, FullName: name}
}

// User implements adapters.Identity: ErrNoUser for one not added.
func (i *Identity) User(_ context.Context, user uuid.UUID) (adapters.User, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failWith != nil {
		return adapters.User{}, i.failWith
	}
	u, ok := i.users[user]
	if !ok {
		return adapters.User{}, adapters.ErrNoUser
	}
	return u, nil
}

// AddStaff makes user a staff member.
func (i *Identity) AddStaff(user uuid.UUID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.staff[user] = true
}

// StepUp makes session's step-up fresh for user.
func (i *Identity) StepUp(user, session uuid.UUID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.steppedUp[[2]uuid.UUID{user, session}] = true
}

// FailWith makes every call fail with err (nil restores).
func (i *Identity) FailWith(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failWith = err
}

func (i *Identity) IsStaff(_ context.Context, user uuid.UUID) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failWith != nil {
		return false, i.failWith
	}
	return i.staff[user], nil
}

func (i *Identity) IsStepUpFresh(_ context.Context, user, session uuid.UUID) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failWith != nil {
		return false, i.failWith
	}
	return i.steppedUp[[2]uuid.UUID{user, session}], nil
}

var _ adapters.Identity = (*Identity)(nil)

// Billing fakes billing's source invoices: one per source key, paid or
// credited on the test's say.
type Billing struct {
	mu        sync.Mutex
	invoices  map[string]uuid.UUID
	requests  map[string]adapters.SourceInvoice
	paid      map[string]bool
	credited  map[string]string
	noProfile map[uuid.UUID]bool
	failWith  error
	Issued    int // calls that made a new invoice
}

// NewBilling is a Billing with no invoices.
func NewBilling() *Billing {
	return &Billing{invoices: map[string]uuid.UUID{}, requests: map[string]adapters.SourceInvoice{}, paid: map[string]bool{},
		credited: map[string]string{}, noProfile: map[uuid.UUID]bool{}}
}

// NoProfile makes tenant's invoices refused, as billing does before its
// profile exists.
func (b *Billing) NoProfile(tenant uuid.UUID, none bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.noProfile[tenant] = none
}

// FailWith makes every call fail with err (nil restores).
func (b *Billing) FailWith(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failWith = err
}

// MarkPaid records a payment on the source's invoice.
func (b *Billing) MarkPaid(sourceKey string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paid[sourceKey] = true
}

// Invoice is the source's invoice and the request that made it.
func (b *Billing) Invoice(sourceKey string) (uuid.UUID, adapters.SourceInvoice, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id, ok := b.invoices[sourceKey]
	return id, b.requests[sourceKey], ok
}

// Credited is the reason the source's invoice was credited with, if it was.
func (b *Billing) Credited(sourceKey string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.credited[sourceKey]
	return r, ok
}

func (b *Billing) IssueSourceInvoice(_ context.Context, in adapters.SourceInvoice) (uuid.UUID, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failWith != nil {
		return uuid.Nil, b.failWith
	}
	if b.noProfile[in.TenantID] {
		return uuid.Nil, adapters.ErrNoBillingProfile
	}
	if id, ok := b.invoices[in.SourceKey]; ok {
		return id, nil
	}
	id := uuid.New()
	b.invoices[in.SourceKey], b.requests[in.SourceKey] = id, in
	b.Issued++
	return id, nil
}

func (b *Billing) CreditSourceInvoice(_ context.Context, _ uuid.UUID, sourceKey, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failWith != nil {
		return b.failWith
	}
	if _, ok := b.invoices[sourceKey]; !ok {
		return adapters.ErrNoInvoice
	}
	if b.paid[sourceKey] {
		return adapters.ErrInvoicePaid
	}
	if _, ok := b.credited[sourceKey]; !ok {
		b.credited[sourceKey] = reason
	}
	return nil
}

var _ adapters.Billing = (*Billing)(nil)

// Mailer fakes applications' email: it records each status email, or
// fails every send after FailWith.
type Mailer struct {
	mu       sync.Mutex
	sent     []adapters.StatusEmail
	failWith error
	delay    time.Duration
}

// NewMailer is a Mailer that has sent nothing.
func NewMailer() *Mailer { return &Mailer{} }

// FailWith makes every send fail (nil: succeed again).
func (m *Mailer) FailWith(err error) { m.mu.Lock(); m.failWith = err; m.mu.Unlock() }

// Delay makes every send take d, as a slow SMTP server would, so
// concurrent sweeps overlap.
func (m *Mailer) Delay(d time.Duration) { m.mu.Lock(); m.delay = d; m.mu.Unlock() }

// SendStatus implements adapters.Mailer; it renders the message as the
// SMTP mailer would, so a test's emails are ones that could be sent.
func (m *Mailer) SendStatus(_ context.Context, e adapters.StatusEmail) error {
	m.mu.Lock()
	delay := m.delay
	m.mu.Unlock()
	time.Sleep(delay)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	if _, err := adapters.StatusMessage("no-reply@vaspro.example", e); err != nil {
		return err
	}
	m.sent = append(m.sent, e)
	return nil
}

// Sent is every status email sent so far, in order.
func (m *Mailer) Sent() []adapters.StatusEmail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]adapters.StatusEmail(nil), m.sent...)
}

var _ adapters.Mailer = (*Mailer)(nil)

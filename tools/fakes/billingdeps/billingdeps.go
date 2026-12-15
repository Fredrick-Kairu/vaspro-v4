// Package billingdeps fakes billing's adapters (internal/billing/adapters)
// for tests: accounts' access checks and account details, and identity's
// staff, step-up and user emails.
package billingdeps

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
)

type member struct{ perms map[string]bool }

// Accounts fakes accounts: members with permissions, and accounts'
// details. FailWith makes every call fail, as accounts down would.
type Accounts struct {
	mu       sync.Mutex
	members  map[[2]uuid.UUID]member
	tenants  map[uuid.UUID]adapters.Tenant
	admins   map[uuid.UUID][]uuid.UUID
	failWith error
	Calls    int
}

// NewAccounts is an Accounts with nobody in it.
func NewAccounts() *Accounts {
	return &Accounts{members: map[[2]uuid.UUID]member{}, tenants: map[uuid.UUID]adapters.Tenant{}}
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

// FailWith makes every call fail with err (nil restores).
func (a *Accounts) FailWith(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failWith = err
}

func (a *Accounts) CheckTenantAccess(_ context.Context, user, tenant uuid.UUID, perm string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Calls++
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

// SetAdmins sets the account's active Admins (task 11.7).
func (a *Accounts) SetAdmins(tenant uuid.UUID, users ...uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admins == nil {
		a.admins = map[uuid.UUID][]uuid.UUID{}
	}
	a.admins[tenant] = users
}

// TenantAdmins implements adapters.Accounts: an account with none set has
// none.
func (a *Accounts) TenantAdmins(_ context.Context, tenant uuid.UUID) ([]uuid.UUID, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Calls++
	if a.failWith != nil {
		return nil, a.failWith
	}
	return append([]uuid.UUID(nil), a.admins[tenant]...), nil
}

func (a *Accounts) DescribeTenant(_ context.Context, tenant uuid.UUID) (adapters.Tenant, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Calls++
	if a.failWith != nil {
		return adapters.Tenant{}, a.failWith
	}
	t, ok := a.tenants[tenant]
	if !ok {
		return adapters.Tenant{}, adapters.ErrNoTenant
	}
	return t, nil
}

// Identity fakes identity: staff, fresh step-ups per session, emails.
type Identity struct {
	mu       sync.Mutex
	staff    map[uuid.UUID]bool
	leads    map[uuid.UUID]bool
	fresh    map[[2]uuid.UUID]bool
	emails   map[uuid.UUID]string
	failWith error
}

// NewIdentity is an Identity with no staff, step-ups or users.
func NewIdentity() *Identity {
	return &Identity{staff: map[uuid.UUID]bool{}, leads: map[uuid.UUID]bool{}, fresh: map[[2]uuid.UUID]bool{}, emails: map[uuid.UUID]string{}}
}

// AddStaff makes user staff.
func (i *Identity) AddStaff(user uuid.UUID) { i.mu.Lock(); i.staff[user] = true; i.mu.Unlock() }

// AddStaffEmail makes user staff, found by email (the ops CLI).
func (i *Identity) AddStaffEmail(user uuid.UUID, email string) {
	i.mu.Lock()
	i.staff[user], i.emails[user] = true, email
	i.mu.Unlock()
}

func (i *Identity) StaffByEmail(_ context.Context, email string) (uuid.UUID, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failWith != nil {
		return uuid.Nil, i.failWith
	}
	for u, e := range i.emails {
		if strings.EqualFold(e, email) && i.staff[u] {
			return u, nil
		}
	}
	return uuid.Nil, adapters.ErrNotStaff
}

// AddFinanceLead makes user a staff member and a finance lead.
func (i *Identity) AddFinanceLead(user uuid.UUID) {
	i.mu.Lock()
	i.staff[user], i.leads[user] = true, true
	i.mu.Unlock()
}

func (i *Identity) IsFinanceLead(_ context.Context, user uuid.UUID) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.staff[user] && i.leads[user], i.failWith
}

// StepUp makes session's step-up fresh for user.
func (i *Identity) StepUp(user, session uuid.UUID) {
	i.mu.Lock()
	i.fresh[[2]uuid.UUID{user, session}] = true
	i.mu.Unlock()
}

// AddUser gives user an email.
func (i *Identity) AddUser(user uuid.UUID, email string) {
	i.mu.Lock()
	i.emails[user] = email
	i.mu.Unlock()
}

// FailWith makes every call fail with err (nil restores).
func (i *Identity) FailWith(err error) { i.mu.Lock(); i.failWith = err; i.mu.Unlock() }

func (i *Identity) IsStaff(_ context.Context, user uuid.UUID) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.staff[user], i.failWith
}

func (i *Identity) IsStepUpFresh(_ context.Context, user, session uuid.UUID) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fresh[[2]uuid.UUID{user, session}], i.failWith
}

func (i *Identity) UserEmail(_ context.Context, user uuid.UUID) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failWith != nil {
		return "", i.failWith
	}
	e, ok := i.emails[user]
	if !ok {
		return "", adapters.ErrNoUser
	}
	return e, nil
}

var (
	_ adapters.Accounts = (*Accounts)(nil)
	_ adapters.Identity = (*Identity)(nil)
)

// Ledger fakes the ledger's postings: a key posted again is a replay of
// the first (the same transaction ID), or a conflict for other lines, a void must name a posting of
// the same client and voids it once, and FailWith makes every call fail,
// as the ledger down would.
type Ledger struct {
	mu       sync.Mutex
	byKey    map[string]uuid.UUID
	postings map[uuid.UUID]adapters.Posting
	voided   map[uuid.UUID]bool
	wallets  map[uuid.UUID]int64
	order    []uuid.UUID
	failWith error
	Calls    int
}

// NewLedger is a Ledger with nothing posted.
func NewLedger() *Ledger {
	return &Ledger{byKey: map[string]uuid.UUID{}, postings: map[uuid.UUID]adapters.Posting{}, voided: map[uuid.UUID]bool{},
		wallets: map[uuid.UUID]int64{}}
}

// FailWith makes every call fail with err (nil restores).
func (l *Ledger) FailWith(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failWith = err
}

// SetMainWallet sets a client's main wallet balance: a posting that
// would take it below zero is refused, as the ledger's BAL-4001.
func (l *Ledger) SetMainWallet(tenant uuid.UUID, minor int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wallets[tenant] = minor
}

// MainWallet is a client's main wallet balance as postings left it.
func (l *Ledger) MainWallet(tenant uuid.UUID) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wallets[tenant]
}

// Postings are what was posted, first first, replays not repeated.
func (l *Ledger) Postings() []adapters.Posting {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]adapters.Posting, len(l.order))
	for i, id := range l.order {
		out[i] = l.postings[id]
	}
	return out
}

// Post implements adapters.Ledger.
func (l *Ledger) Post(_ context.Context, p adapters.Posting) (uuid.UUID, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.Calls++
	if l.failWith != nil {
		return uuid.Nil, l.failWith
	}
	if id, ok := l.byKey[p.TenantID.String()+"|"+p.Key]; ok {
		// As the ledger: a key reused for other lines is a conflict.
		if !reflect.DeepEqual(l.postings[id].Lines, p.Lines) || l.postings[id].Type != p.Type {
			return uuid.Nil, errors.New("billingdeps: idempotency key reused with a different posting")
		}
		return id, nil
	}
	if p.Voids != nil {
		orig, ok := l.postings[*p.Voids]
		if !ok || orig.TenantID != p.TenantID {
			return uuid.Nil, errors.New("billingdeps: no such posting to void")
		}
		if l.voided[*p.Voids] {
			return uuid.Nil, errors.New("billingdeps: already voided")
		}
		l.voided[*p.Voids] = true
	}
	wallet := l.wallets[p.TenantID]
	for _, line := range p.Lines {
		if line.AccountType == "main_wallet" {
			if line.Debit {
				wallet -= line.AmountMinor
			} else {
				wallet += line.AmountMinor
			}
		}
	}
	if wallet < 0 {
		return uuid.Nil, adapters.ErrInsufficientBalance
	}
	l.wallets[p.TenantID] = wallet
	id := uuid.New()
	l.byKey[p.TenantID.String()+"|"+p.Key] = id
	l.postings[id] = p
	l.order = append(l.order, id)
	return id, nil
}

// Mailer fakes billing's email (task 9.8): it records each reminder, or
// fails every send after FailWith.
type Mailer struct {
	mu         sync.Mutex
	sent       []adapters.Reminder
	deliveries []adapters.Delivery
	alerts     []adapters.WalletAlert
	failWith   error
}

// NewMailer is a Mailer that has sent nothing.
func NewMailer() *Mailer { return &Mailer{} }

// FailWith makes every send fail (nil: succeed again).
func (m *Mailer) FailWith(err error) { m.mu.Lock(); m.failWith = err; m.mu.Unlock() }

// SendReminder implements adapters.Mailer.
func (m *Mailer) SendReminder(_ context.Context, r adapters.Reminder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	m.sent = append(m.sent, r)
	return nil
}

// Reminders are the reminders sent, oldest first.
func (m *Mailer) Reminders() []adapters.Reminder {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]adapters.Reminder(nil), m.sent...)
}

// SendDocument implements adapters.Mailer.
func (m *Mailer) SendDocument(_ context.Context, d adapters.Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	m.deliveries = append(m.deliveries, d)
	return nil
}

// Deliveries are the documents emailed, oldest first.
func (m *Mailer) Deliveries() []adapters.Delivery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]adapters.Delivery(nil), m.deliveries...)
}

// SendWalletAlert implements adapters.Mailer.
func (m *Mailer) SendWalletAlert(_ context.Context, a adapters.WalletAlert) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	m.alerts = append(m.alerts, a)
	return nil
}

// WalletAlerts are the wallet alerts emailed, oldest first.
func (m *Mailer) WalletAlerts() []adapters.WalletAlert {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]adapters.WalletAlert(nil), m.alerts...)
}

var _ adapters.Mailer = (*Mailer)(nil)

// PDF fakes the PDF renderer: the page's HTML behind a PDF header, so a
// test reads what was rendered; FailWith makes it fail.
type PDF struct {
	mu       sync.Mutex
	Pages    [][]byte
	failWith error
}

// FailWith makes every render fail (nil: succeed again).
func (p *PDF) FailWith(err error) { p.mu.Lock(); p.failWith = err; p.mu.Unlock() }

// Render implements adapters.PDFRenderer.
func (p *PDF) Render(_ context.Context, html []byte) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failWith != nil {
		return nil, p.failWith
	}
	p.Pages = append(p.Pages, html)
	return append([]byte("%PDF-1.7 fake\n"), html...), nil
}

var _ adapters.PDFRenderer = (*PDF)(nil)

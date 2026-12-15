// Package ussddeps fakes ussd's adapters (internal/ussd/adapters) for
// tests: accounts' access checks.
package ussddeps

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
)

// Accounts fakes accounts: members with permissions. FailWith makes
// every check fail, as accounts down would.
type Accounts struct {
	mu       sync.Mutex
	members  map[[2]uuid.UUID]map[string]bool
	failWith error
}

var _ adapters.Accounts = (*Accounts)(nil)

// NewAccounts is an Accounts with nobody in it.
func NewAccounts() *Accounts { return &Accounts{members: map[[2]uuid.UUID]map[string]bool{}} }

// AddMember lets user work in tenant with the permissions given.
func (a *Accounts) AddMember(tenant, user uuid.UUID, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := map[string]bool{}
	for _, p := range perms {
		m[p] = true
	}
	a.members[[2]uuid.UUID{tenant, user}] = m
}

// FailWith makes every check return err (nil to stop).
func (a *Accounts) FailWith(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failWith = err
}

// CheckTenantAccess implements adapters.Accounts.
func (a *Accounts) CheckTenantAccess(_ context.Context, user, tenant uuid.UUID, perm string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failWith != nil {
		return a.failWith
	}
	m, ok := a.members[[2]uuid.UUID{tenant, user}]
	switch {
	case !ok:
		return adapters.ErrNoTenantAccess
	case !m[perm]:
		return adapters.ErrPermissionDenied
	}
	return nil
}

// Billing fakes billing's answers about assets: each source's unpaid
// invoices; a source not set isn't found. FailWith makes every call fail.
type Billing struct {
	mu       sync.Mutex
	unpaid   map[uuid.UUID]int
	asked    int
	failWith error
}

var _ adapters.Billing = (*Billing)(nil)

// NewBilling is a Billing that knows no asset.
func NewBilling() *Billing { return &Billing{unpaid: map[uuid.UUID]int{}} }

// SetUnpaid makes source found with n unpaid invoices.
func (b *Billing) SetUnpaid(source uuid.UUID, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unpaid[source] = n
}

// FailWith makes every call return err (nil to stop).
func (b *Billing) FailWith(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failWith = err
}

// Asked is how many times billing was asked.
func (b *Billing) Asked() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.asked
}

// AssetStanding implements adapters.Billing.
func (b *Billing) AssetStanding(_ context.Context, _ uuid.UUID, _ string, source uuid.UUID) (bool, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked++
	if b.failWith != nil {
		return false, 0, b.failWith
	}
	n, ok := b.unpaid[source]
	return ok, n, nil
}

// Ledger fakes the ledger for ussd (task 11.7): each tenant's USSD tokens
// (plenty unless set), each network's rate (1 unless set), holds keyed by
// session, captured once. FailWith fails every call; Block makes holds
// wait until their context ends, as a ledger too slow for the budget.
type Ledger struct {
	mu       sync.Mutex
	tokens   map[uuid.UUID]decimal.Decimal
	rates    map[string]decimal.Decimal
	holds    map[uuid.UUID]decimal.Decimal // session → tokens
	captures map[uuid.UUID]int
	outcome  string
	autoBuy  map[uuid.UUID]bool
	alerts   map[uuid.UUID]string
	levels   map[uuid.UUID]decimal.Decimal
	clients  map[uuid.UUID]decimal.Decimal // a client's level, kept over the system's
	failWith error
	capErr   error
	block    bool
	noRate   map[string]bool
	asked    []string // the currencies Wallet was asked for
}

var _ adapters.Ledger = (*Ledger)(nil)

// NewLedger is a Ledger with plenty of tokens for everyone.
func NewLedger() *Ledger {
	return &Ledger{tokens: map[uuid.UUID]decimal.Decimal{}, rates: map[string]decimal.Decimal{}, holds: map[uuid.UUID]decimal.Decimal{},
		captures: map[uuid.UUID]int{}, outcome: "captured", autoBuy: map[uuid.UUID]bool{}, alerts: map[uuid.UUID]string{},
		levels: map[uuid.UUID]decimal.Decimal{}, clients: map[uuid.UUID]decimal.Decimal{}}
}

// SetTokens sets the tenant's available USSD tokens.
func (l *Ledger) SetTokens(tenant uuid.UUID, tokens string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokens[tenant] = decimal.RequireFromString(tokens)
}

// SetRate sets a network's tokens per session.
func (l *Ledger) SetRate(network, tokens string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rates[network] = decimal.RequireFromString(tokens)
}

// NoRate makes the network have no USSD rate card.
func (l *Ledger) NoRate(network string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.noRate == nil {
		l.noRate = map[string]bool{}
	}
	l.noRate[network] = true
}

// WalletCurrencies are the currencies Wallet was asked for, in order.
func (l *Ledger) WalletCurrencies() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.asked...)
}

// SetOutcome sets what a capture answers (captured unless set).
func (l *Ledger) SetOutcome(outcome string) { l.mu.Lock(); l.outcome = outcome; l.mu.Unlock() }

// SetAutoBuy turns the tenant's USSD auto-buy rule on or off.
func (l *Ledger) SetAutoBuy(tenant uuid.UUID, on bool) {
	l.mu.Lock()
	l.autoBuy[tenant] = on
	l.mu.Unlock()
}

// SetAlert sets the tenant's USSD wallet's alert.
func (l *Ledger) SetAlert(tenant uuid.UUID, alert string) {
	l.mu.Lock()
	l.alerts[tenant] = alert
	l.mu.Unlock()
}

// SetClientLevel sets a level the client chose, kept over the system's.
func (l *Ledger) SetClientLevel(tenant uuid.UUID, level string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clients[tenant] = decimal.RequireFromString(level)
}

// FailWith makes every call return err (nil to stop).
func (l *Ledger) FailWith(err error) { l.mu.Lock(); l.failWith = err; l.mu.Unlock() }

// FailCaptures makes captures alone return err (nil to stop).
func (l *Ledger) FailCaptures(err error) { l.mu.Lock(); l.capErr = err; l.mu.Unlock() }

// Block makes holds wait for their context to end (false to stop).
func (l *Ledger) Block(on bool) { l.mu.Lock(); l.block = on; l.mu.Unlock() }

// Holds is how many holds were placed.
func (l *Ledger) Holds() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.holds) }

// Captures is how many times the session's hold was captured.
func (l *Ledger) Captures(session uuid.UUID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.captures[session]
}

// Level is the tenant's system level, and whether one is set.
func (l *Ledger) Level(tenant uuid.UUID) (decimal.Decimal, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v, ok := l.levels[tenant]
	return v, ok
}

// RateFor implements adapters.Ledger.
func (l *Ledger) RateFor(_ context.Context, _ uuid.UUID, _, network string, _ time.Time) (decimal.Decimal, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWith != nil {
		return decimal.Zero, l.failWith
	}
	if l.noRate[network] {
		return decimal.Zero, adapters.ErrNoRate
	}
	if r, ok := l.rates[network]; ok {
		return r, nil
	}
	return decimal.NewFromInt(1), nil
}

// Hold implements adapters.Ledger.
func (l *Ledger) Hold(ctx context.Context, h adapters.SessionHold) error {
	l.mu.Lock()
	block := l.block
	l.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWith != nil {
		return l.failWith
	}
	if _, ok := l.holds[h.Session]; ok {
		return nil // the ledger's replay
	}
	have, ok := l.tokens[h.Tenant]
	if !ok {
		have = decimal.NewFromInt(1_000_000)
	}
	if have.LessThan(h.Tokens) {
		return adapters.ErrNoTokens
	}
	l.tokens[h.Tenant] = have.Sub(h.Tokens)
	l.holds[h.Session] = h.Tokens
	return nil
}

// Capture implements adapters.Ledger.
func (l *Ledger) Capture(_ context.Context, _, session uuid.UUID, tokens decimal.Decimal) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWith != nil {
		return "", l.failWith
	}
	if l.capErr != nil {
		return "", l.capErr
	}
	if held, ok := l.holds[session]; !ok || !held.Equal(tokens) {
		return "", errors.New("ussddeps: no such hold, or another amount")
	}
	l.captures[session]++
	return l.outcome, nil
}

// Wallet implements adapters.Ledger.
func (l *Ledger) Wallet(_ context.Context, tenant uuid.UUID, currency string) (adapters.Wallet, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, currency)
	if l.failWith != nil {
		return adapters.Wallet{}, l.failWith
	}
	have, ok := l.tokens[tenant]
	if !ok {
		have = decimal.NewFromInt(1_000_000)
	}
	w := adapters.Wallet{TokensAvailable: have, Alert: "none"}
	if a, ok := l.alerts[tenant]; ok {
		w.Alert = a
	}
	if v, ok := l.clients[tenant]; ok {
		w.Level = &v
	} else if v, ok := l.levels[tenant]; ok {
		w.Level = &v
	}
	return w, nil
}

// AutoBuyEnabled implements adapters.Ledger.
func (l *Ledger) AutoBuyEnabled(_ context.Context, tenant uuid.UUID, _ string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWith != nil {
		return false, l.failWith
	}
	return l.autoBuy[tenant], nil
}

// SetLowBalanceLevel implements adapters.Ledger.
func (l *Ledger) SetLowBalanceLevel(_ context.Context, tenant uuid.UUID, _ string, level decimal.Decimal) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWith != nil {
		return false, l.failWith
	}
	if _, ok := l.clients[tenant]; ok {
		return true, nil
	}
	if level.IsZero() {
		delete(l.levels, tenant)
	} else {
		l.levels[tenant] = level
	}
	return false, nil
}

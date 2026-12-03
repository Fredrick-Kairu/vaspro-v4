// Package messagingdeps fakes the services messaging asks (task 7.2):
// accounts (a user's access, an account's profile), contacts (consent)
// and the ledger (rates and token holds). Each answers from what a test
// set; Fail makes it error, as the service being down would.
package messagingdeps

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
)

// ErrDown is what a failed fake returns.
var ErrDown = errors.New("messagingdeps: unavailable")

// Access fakes accounts' CheckTenantAccess: nobody has access until a
// test grants it.
type Access struct {
	mu      sync.Mutex
	granted map[[2]uuid.UUID][]string
	down    bool
}

func NewAccess() *Access { return &Access{granted: map[[2]uuid.UUID][]string{}} }

// Grant gives user these permissions in tenant.
func (a *Access) Grant(user, tenant uuid.UUID, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.granted[[2]uuid.UUID{user, tenant}] = perms
}

// Fail makes every check error.
func (a *Access) Fail() { a.mu.Lock(); a.down = true; a.mu.Unlock() }

// CheckAccess implements adapters.Access.
func (a *Access) CheckAccess(_ context.Context, user, tenant uuid.UUID, permission string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return ErrDown
	}
	perms, ok := a.granted[[2]uuid.UUID{user, tenant}]
	switch {
	case !ok:
		return adapters.ErrNoTenantAccess
	case !slices.Contains(perms, permission):
		return adapters.ErrPermissionDenied
	}
	return nil
}

// Accounts fakes accounts' DescribeTenant.
type Accounts struct {
	mu       sync.Mutex
	profiles map[uuid.UUID]adapters.TenantProfile
	down     bool
}

func NewAccounts() *Accounts { return &Accounts{profiles: map[uuid.UUID]adapters.TenantProfile{}} }

// Starter is a Kenyan account on starter with SMS enabled and OD-04's
// caps.
func Starter() adapters.TenantProfile {
	return adapters.TenantProfile{
		CountryCode: "KE", Currency: "KES", Timezone: "Africa/Nairobi", Status: "active", Tier: "starter",
		Services: map[string]string{"sms": "enabled"},
		TierCaps: []adapters.TierCap{{Metric: "sms_messages", Period: "day", Value: 500}, {Metric: "sms_messages", Period: "month", Value: 5000}},
	}
}

// Set gives tenant a profile.
func (a *Accounts) Set(tenant uuid.UUID, p adapters.TenantProfile) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.profiles[tenant] = p
}

// Fail makes every call error.
func (a *Accounts) Fail() { a.mu.Lock(); a.down = true; a.mu.Unlock() }

// DescribeTenant implements adapters.Accounts.
func (a *Accounts) DescribeTenant(_ context.Context, tenant uuid.UUID) (adapters.TenantProfile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return adapters.TenantProfile{}, ErrDown
	}
	p, ok := a.profiles[tenant]
	if !ok {
		return adapters.TenantProfile{}, adapters.ErrUnknownTenant
	}
	return p, nil
}

// Contacts fakes contacts' CheckConsent and audiences: every number is
// allowed unless a test blocked it, and a group or segment is the numbers
// a test gave it.
type Contacts struct {
	mu        sync.Mutex
	blocked   map[string]string // E.164 → reason
	calls     int
	down      bool
	audiences map[uuid.UUID]*audience
}

// audience is n numbers, made by number(i) as they're read so a large one
// costs no memory; broken is a segment that can no longer be used.
type audience struct {
	n      int
	number func(i int) string
	broken bool
}

func NewContacts() *Contacts {
	return &Contacts{blocked: map[string]string{}, audiences: map[uuid.UUID]*audience{}}
}

// SetAudience makes a group or segment of the numbers, in order.
func (c *Contacts) SetAudience(id uuid.UUID, numbers ...string) {
	list := slices.Clone(numbers)
	c.SetGeneratedAudience(id, len(list), func(i int) string { return list[i] })
}

// SetGeneratedAudience makes a group or segment of n numbers, number(i)
// each.
func (c *Contacts) SetGeneratedAudience(id uuid.UUID, n int, number func(i int) string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.audiences[id] = &audience{n: n, number: number}
}

// RemoveAudience deletes it (NOT_FOUND from then on).
func (c *Contacts) RemoveAudience(id uuid.UUID) { c.mu.Lock(); delete(c.audiences, id); c.mu.Unlock() }

// BreakAudience makes a segment unusable (FAILED_PRECONDITION).
func (c *Contacts) BreakAudience(id uuid.UUID) {
	c.mu.Lock()
	c.audiences[id].broken = true
	c.mu.Unlock()
}

func (c *Contacts) audience(a adapters.Audience) (*audience, error) {
	id := a.GroupID
	if id == uuid.Nil {
		id = a.SegmentID
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return nil, ErrDown
	}
	au, ok := c.audiences[id]
	switch {
	case !ok:
		return nil, adapters.ErrAudienceNotFound
	case au.broken:
		return nil, adapters.ErrAudienceInvalid
	}
	return au, nil
}

// CountAudience implements adapters.Contacts.
func (c *Contacts) CountAudience(_ context.Context, _ uuid.UUID, a adapters.Audience, _ string) (int64, error) {
	au, err := c.audience(a)
	if err != nil {
		return 0, err
	}
	allowed := int64(0)
	for i := range au.n {
		if c.allowed(au.number(i)) {
			allowed++
		}
	}
	return allowed, nil
}

func (c *Contacts) allowed(n string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, blocked := c.blocked[n]
	return !blocked
}

// ExpandAudience implements adapters.Contacts: pages of pageSize, the
// cursor the next index.
func (c *Contacts) ExpandAudience(_ context.Context, _ uuid.UUID, a adapters.Audience, _ string, cursor string, pageSize int) (adapters.AudienceStream, error) {
	if _, err := c.audience(a); err != nil {
		return nil, err
	}
	at := 0
	if cursor != "" {
		var err error
		if at, err = strconv.Atoi(cursor); err != nil {
			return nil, errors.New("messagingdeps: not a cursor")
		}
	}
	return &audienceStream{c: c, a: a, at: at, size: pageSize}, nil
}

type audienceStream struct {
	c        *Contacts
	a        adapters.Audience
	at, size int
	done     bool
}

func (s *audienceStream) Next() (adapters.AudiencePage, error) {
	if s.done {
		return adapters.AudiencePage{}, io.EOF
	}
	au, err := s.c.audience(s.a)
	if err != nil {
		return adapters.AudiencePage{}, err
	}
	page := adapters.AudiencePage{Blocked: map[string]int64{}}
	end := min(s.at+s.size, au.n)
	for i := s.at; i < end; i++ {
		n := au.number(i)
		if s.c.allowed(n) {
			page.Numbers = append(page.Numbers, n)
			continue
		}
		s.c.mu.Lock()
		page.Blocked[s.c.blocked[n]]++
		s.c.mu.Unlock()
	}
	s.at = end
	page.Last = end >= au.n
	if !page.Last {
		page.Next = strconv.Itoa(end)
	}
	s.done = page.Last
	return page, nil
}

func (s *audienceStream) Close() {}

// Block refuses number with reason (opted_out, suppressed, no_consent).
func (c *Contacts) Block(number, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blocked[number] = reason
}

// Calls is how many CheckConsent calls were made.
func (c *Contacts) Calls() int { c.mu.Lock(); defer c.mu.Unlock(); return c.calls }

// Fail makes every call error.
func (c *Contacts) Fail() { c.mu.Lock(); c.down = true; c.mu.Unlock() }

// CheckConsent implements adapters.Contacts.
func (c *Contacts) CheckConsent(_ context.Context, _ uuid.UUID, _ string, numbers []string) ([]adapters.Consent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.down {
		return nil, ErrDown
	}
	out := make([]adapters.Consent, len(numbers))
	for i, n := range numbers {
		reason, blocked := c.blocked[n]
		out[i] = adapters.Consent{Number: n, Allowed: !blocked, Reason: reason}
	}
	return out, nil
}

// Ledger fakes the ledger's rates and token holds: a rate per country
// (none until set), and SMS tokens per tenant that holds draw on.
type Ledger struct {
	mu     sync.Mutex
	rates  map[string]decimal.Decimal
	tokens map[pool]decimal.Decimal
	held   map[adapters.HoldRef]adapters.TokenHold
	// noSandboxAutoBuy turns off the sandbox wallets' starting auto-buy.
	noSandboxAutoBuy bool
	autoBuys         int
	settled          map[adapters.HoldRef]Settled
	holdFail         bool
	// settleCalls counts every SettleHold, accepted or refused.
	settleCalls map[adapters.HoldRef]int
	settleFail  bool
	onHold      func(adapters.TokenHold)
}

// OnHold runs fn after each hold is placed, outside the fake's lock (a
// test's way to act between a hold and what follows it).
func (l *Ledger) OnHold(fn func(adapters.TokenHold)) { l.mu.Lock(); l.onHold = fn; l.mu.Unlock() }

// Settled is what a hold ended with.
type Settled struct {
	Tokens decimal.Decimal
	Events int64
}

func NewLedger() *Ledger {
	return &Ledger{
		rates: map[string]decimal.Decimal{}, tokens: map[pool]decimal.Decimal{},
		held: map[adapters.HoldRef]adapters.TokenHold{}, settled: map[adapters.HoldRef]Settled{},
		settleCalls: map[adapters.HoldRef]int{},
	}
}

// FailSettles makes every capture and release error until Recover.
func (l *Ledger) FailSettles() { l.mu.Lock(); l.settleFail = true; l.mu.Unlock() }

// Recover ends FailSettles and FailHolds.
func (l *Ledger) Recover() { l.mu.Lock(); l.settleFail, l.holdFail = false, false; l.mu.Unlock() }

// SettleCalls is how many times a hold's capture or release was asked for.
func (l *Ledger) SettleCalls(ref adapters.HoldRef) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.settleCalls[ref]
}

// SettledAs is what a hold was captured for, if it was settled.
func (l *Ledger) SettledAs(ref adapters.HoldRef) (Settled, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.settled[ref]
	return s, ok
}

// SetRate sets a country's tokens per event.
func (l *Ledger) SetRate(country string, rate decimal.Decimal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rates[country] = rate
}

// RemoveRate takes a country's rate away.
func (l *Ledger) RemoveRate(country string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.rates, country)
}

// Fund gives tenant SMS tokens.
func (l *Ledger) Fund(tenant uuid.UUID, tokens decimal.Decimal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokens[pool{tenant, false}] = l.tokens[pool{tenant, false}].Add(tokens)
}

// pool is a tenant's live or sandbox (XTS) SMS tokens.
type pool struct {
	tenant  uuid.UUID
	sandbox bool
}

func poolOf(tenant uuid.UUID, currency string) pool { return pool{tenant, currency == SandboxCurrency} }

// SandboxCurrency is the ledger's sandbox money (task 8.2b).
const SandboxCurrency = "XTS"

// SandboxAutoBuy is what the fake buys into an empty sandbox wallet, as
// the ledger's starting rule does (1,000 tokens at 0.80, task 8.2b).
var SandboxAutoBuy = adapters.AutoBuy{Tokens: decimal.NewFromInt(1000), CostMinor: 80000}

// NoSandboxAutoBuy turns the sandbox wallets' starting rule off, as a
// developer can.
func (l *Ledger) NoSandboxAutoBuy() { l.mu.Lock(); l.noSandboxAutoBuy = true; l.mu.Unlock() }

// AutoBuys is how many sandbox auto-buys the fake made.
func (l *Ledger) AutoBuys() int { l.mu.Lock(); defer l.mu.Unlock(); return l.autoBuys }

// FailHolds makes every hold error, as the ledger being down would.
func (l *Ledger) FailHolds() { l.mu.Lock(); l.holdFail = true; l.mu.Unlock() }

// Holds is every hold placed and not settled.
func (l *Ledger) Holds() map[adapters.HoldRef]adapters.TokenHold {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[adapters.HoldRef]adapters.TokenHold{}
	for k, v := range l.held {
		out[k] = v
	}
	return out
}

// Available is tenant's tokens not held.
func (l *Ledger) Available(tenant uuid.UUID) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.available(pool{tenant, false})
}

// AvailableSandbox is the tenant's sandbox tokens not held.
func (l *Ledger) AvailableSandbox(tenant uuid.UUID) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.available(pool{tenant, true})
}

func (l *Ledger) available(p pool) decimal.Decimal {
	free := l.tokens[p]
	for _, h := range l.held {
		if poolOf(h.Tenant, h.Currency) == p {
			free = free.Sub(h.Tokens)
		}
	}
	return free
}

// AvailableTokens implements adapters.Ledger.
func (l *Ledger) AvailableTokens(_ context.Context, tenant uuid.UUID, currency string) (decimal.Decimal, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.available(poolOf(tenant, currency)), nil
}

// RateFor implements adapters.Ledger.
func (l *Ledger) RateFor(_ context.Context, q adapters.RateQuery) (decimal.Decimal, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.rates[q.Country]
	if !ok {
		return decimal.Zero, adapters.ErrNoRate
	}
	return r, nil
}

// HoldTokens implements adapters.Ledger; the same hold again is a replay.
func (l *Ledger) HoldTokens(_ context.Context, h adapters.TokenHold) (*adapters.AutoBuy, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holdFail {
		return nil, ErrDown
	}
	if _, ok := l.held[h.Ref]; ok {
		return nil, nil
	}
	p := poolOf(h.Tenant, h.Currency)
	var bought *adapters.AutoBuy
	if p.sandbox && !l.noSandboxAutoBuy && l.available(p).LessThan(h.Tokens.Add(decimal.NewFromInt(100))) {
		b := SandboxAutoBuy
		b.TransactionID = uuid.New()
		l.tokens[p] = l.tokens[p].Add(b.Tokens)
		l.autoBuys++
		bought = &b
	}
	if l.available(p).LessThan(h.Tokens) {
		return nil, adapters.ErrInsufficientTokens
	}
	l.held[h.Ref] = h
	if fn := l.onHold; fn != nil {
		l.mu.Unlock()
		fn(h)
		l.mu.Lock()
	}
	return bought, nil
}

// SettleHold implements adapters.Ledger.
func (l *Ledger) SettleHold(_ context.Context, tenant uuid.UUID, ref adapters.HoldRef, tokens decimal.Decimal, events int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settleCalls[ref]++
	if l.settleFail {
		return errors.New("messagingdeps: the ledger is down")
	}
	h, ok := l.held[ref]
	if !ok {
		return errors.New("messagingdeps: no such hold")
	}
	delete(l.held, ref)
	p := poolOf(tenant, h.Currency)
	l.tokens[p] = l.tokens[p].Sub(tokens)
	l.settled[ref] = Settled{Tokens: tokens, Events: events}
	return nil
}

// Released reports a hold settled with nothing billable.
func (l *Ledger) Released(ref adapters.HoldRef) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.settled[ref]
	return ok && s.Tokens.IsZero()
}

// Engine is a scripted adapters.SMSEngine: each hand-off is recorded,
// and a correlator can be made to fail its next attempts.
type Engine struct {
	mu        sync.Mutex
	attempts  map[string]int
	sent      []adapters.QuickHandOff
	failNext  map[string][]error
	stalled   map[string]chan struct{}
	batches   []Batch
	batchFail []error
	tries     int
}

// Batch is one confirmed VASPRO_OUTBOX_API hand-off.
type Batch struct {
	CampaignID  int64
	Correlators []string
	Items       []adapters.BatchItem
}

var _ adapters.SMSEngine = (*Engine)(nil)

// NewEngine starts with every hand-off confirmed.
func NewEngine() *Engine {
	return &Engine{attempts: map[string]int{}, failNext: map[string][]error{}, stalled: map[string]chan struct{}{}}
}

// Stall makes the correlator's hand-offs wait, counted as attempts, until
// release is called.
func (e *Engine) Stall(c string) (release func()) {
	ch := make(chan struct{})
	e.mu.Lock()
	e.stalled[c] = ch
	e.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// FailNext makes the correlator's next attempts return errs, in order.
func (e *Engine) FailNext(c string, errs ...error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failNext[c] = append(e.failNext[c], errs...)
}

// Attempts is how many times the correlator was handed off, failed or not.
func (e *Engine) Attempts(c string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attempts[c]
}

// Sent is every confirmed hand-off, in order.
func (e *Engine) Sent() []adapters.QuickHandOff {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]adapters.QuickHandOff(nil), e.sent...)
}

// HandOffQuick implements adapters.SMSEngine.
func (e *Engine) HandOffQuick(_ context.Context, h adapters.QuickHandOff) (adapters.QueueName, error) {
	c := h.Correlator.String()
	e.mu.Lock()
	e.attempts[c]++
	stall := e.stalled[c]
	e.mu.Unlock()
	if stall != nil {
		<-stall
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if errs := e.failNext[c]; len(errs) > 0 {
		e.failNext[c] = errs[1:]
		return "", errs[0]
	}
	e.sent = append(e.sent, h)
	return adapters.QueueQuick, nil
}

// FailNextBatches makes the next batch hand-offs return errs, in order.
func (e *Engine) FailNextBatches(errs ...error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.batchFail = append(e.batchFail, errs...)
}

// Batches is every confirmed batch, in order.
func (e *Engine) Batches() []Batch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.batches)
}

// BatchTries is how many batch hand-offs were tried, failed or not.
func (e *Engine) BatchTries() int { e.mu.Lock(); defer e.mu.Unlock(); return e.tries }

// HandOffBatch implements adapters.SMSEngine.
func (e *Engine) HandOffBatch(_ context.Context, campaignID int64, items []adapters.BatchItem) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tries++
	if len(e.batchFail) > 0 {
		err := e.batchFail[0]
		e.batchFail = e.batchFail[1:]
		return 0, err
	}
	b := Batch{CampaignID: campaignID, Items: slices.Clone(items)}
	for _, it := range items {
		b.Correlators = append(b.Correlators, it.Correlator.String())
	}
	e.batches = append(e.batches, b)
	return len(items), nil
}

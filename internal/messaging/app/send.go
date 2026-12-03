package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// SendRequest is one SMS (docs/api/messaging.yaml's sendMessage).
type SendRequest struct {
	To            string
	SenderID      string
	Text          string
	Purpose       domain.Purpose
	OutsideWindow domain.OutsideWindow // empty: queue
	ClientRef     string
}

// BatchItem is one message of a batch.
type BatchItem struct {
	To        string
	Text      string
	ClientRef string
}

// BatchRequest is up to 1,000 SMS with one sender and purpose.
type BatchRequest struct {
	SenderID      string
	Purpose       domain.Purpose
	OutsideWindow domain.OutsideWindow
	Items         []BatchItem
}

// MaxBatch is the most messages in one batch request.
const MaxBatch = 1000

// BatchResult is a batch's messages, in the order sent.
type BatchResult struct {
	Accepted int
	Rejected int
	Messages []Message
}

// account is what one request knows about the account it sends for.
type account struct {
	tenant  uuid.UUID
	profile adapters.TenantProfile
	pack    *packs.Pack
	zone    *time.Location // the client's: day and month for limits
	window  domain.SendWindow
	winZone *time.Location // the pack's window's
	limits  []domain.Limit
	now     time.Time
	// env is the messages' environment; sandbox has the country's reserved
	// numbers (task 7.13).
	env     string
	sandbox *packs.Sandbox
	// explorer is the user behind an API explorer call (task 8.3).
	explorer uuid.UUID
}

// SendMessage checks, rates, counts and holds one SMS, then stores it
// accepted or queued (task 7.2, data model §11). A refusal is returned
// as *Refused and nothing is stored; whatever was counted or held for it
// is given back.
func (s *Service) SendMessage(ctx context.Context, c Caller, tenant uuid.UUID, req SendRequest) (Message, error) {
	if err := checkPurpose(req.Purpose, req.OutsideWindow); err != nil {
		return Message{}, err
	}
	acct, err := s.prepare(ctx, c, tenant)
	if err != nil {
		return Message{}, err
	}
	plan, err := s.plan(acct, req.To, req.SenderID, req.Text)
	if err != nil {
		return Message{}, err
	}
	consent, err := s.Contacts.CheckConsent(ctx, tenant, string(req.Purpose), []string{plan.Recipient.E164})
	if err != nil {
		return Message{}, fmt.Errorf("app: checking consent: %w", err)
	}
	return s.admit(ctx, acct, c, plan, consent[0], req)
}

// SendBatch sends up to 1,000 SMS: the sender ID is checked once for the
// whole request, then each message on its own, a refused one stored
// rejected with its code (data model §11).
func (s *Service) SendBatch(ctx context.Context, c Caller, tenant uuid.UUID, req BatchRequest) (BatchResult, error) {
	if len(req.Items) == 0 || len(req.Items) > MaxBatch {
		return BatchResult{}, fmt.Errorf("%w: a batch has 1 to %d messages", ErrValidation, MaxBatch)
	}
	if err := checkPurpose(req.Purpose, req.OutsideWindow); err != nil {
		return BatchResult{}, err
	}
	acct, err := s.prepare(ctx, c, tenant)
	if err != nil {
		return BatchResult{}, err
	}
	if _, err := domain.SenderID(req.SenderID, acct.pack.SMS.SenderIDs); err != nil {
		return BatchResult{}, refuse(problem.RTE6020, "sender ID %q isn't one VASPRO sends on here", req.SenderID)
	}

	plans := make([]domain.Plan, len(req.Items))
	refusals := make([]error, len(req.Items))
	var numbers []string
	for i, it := range req.Items {
		plans[i], refusals[i] = s.plan(acct, it.To, req.SenderID, it.Text)
		if refusals[i] == nil {
			numbers = append(numbers, plans[i].Recipient.E164)
		}
	}
	consent := map[string]adapters.Consent{}
	if len(numbers) > 0 {
		answers, err := s.Contacts.CheckConsent(ctx, tenant, string(req.Purpose), numbers)
		if err != nil {
			return BatchResult{}, fmt.Errorf("app: checking consent: %w", err)
		}
		for i, a := range answers {
			consent[numbers[i]] = a
		}
	}

	var out BatchResult
	for i, it := range req.Items {
		one := SendRequest{To: it.To, SenderID: req.SenderID, Text: it.Text, Purpose: req.Purpose, OutsideWindow: req.OutsideWindow, ClientRef: it.ClientRef}
		var m Message
		err := refusals[i]
		if err == nil {
			m, err = s.admit(ctx, acct, c, plans[i], consent[plans[i].Recipient.E164], one)
		}
		var r *Refused
		switch {
		case errors.As(err, &r):
			m, err = s.storeRejected(ctx, acct, plans[i], one, r)
			if err != nil {
				return out, err
			}
			out.Rejected++
		case err != nil:
			return out, err
		default:
			out.Accepted++
		}
		out.Messages = append(out.Messages, m)
	}
	return out, nil
}

func checkPurpose(p domain.Purpose, o domain.OutsideWindow) error {
	if p != domain.Transactional && p != domain.Promotional {
		return fmt.Errorf("%w: purpose %q", ErrValidation, p)
	}
	if o != "" && o != domain.OutsideQueue && o != domain.OutsideReject {
		return fmt.Errorf("%w: outside_window %q", ErrValidation, o)
	}
	return nil
}

// prepare authorizes a send and gathers the account: its profile (live
// SMS needs an active account with SMS enabled, KYC-4020), its country's
// pack and its own limits.
func (s *Service) prepare(ctx context.Context, c Caller, tenant uuid.UUID) (account, error) {
	if err := s.authorize(ctx, c, tenant, PermSend); err != nil {
		return account{}, err
	}
	acct, err := s.loadAccount(ctx, tenant, c.Env())
	acct.explorer = c.ExplorerUser
	return acct, err
}

// unlessZero is id, or NULL for the zero UUID.
func unlessZero(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: id != uuid.Nil} }

// loadAccount gathers what a send in env needs about the account, with no
// caller to check: a campaign's runner (task 7.11) has none. A sandbox
// send needs only an active account, whatever its tier, and a country
// with reserved numbers (task 7.13).
func (s *Service) loadAccount(ctx context.Context, tenant uuid.UUID, env string) (account, error) {
	profile, err := s.Accounts.DescribeTenant(ctx, tenant)
	if errors.Is(err, adapters.ErrUnknownTenant) {
		return account{}, ErrNotFound
	}
	if err != nil {
		return account{}, fmt.Errorf("app: describing the account: %w", err)
	}
	var sandbox *packs.Sandbox
	switch {
	case env == EnvSandbox && profile.Status != "active":
		return account{}, refuse(problem.KYC4020, "the account isn't active")
	case env == EnvSandbox:
		if sandbox = s.Sandboxes[profile.CountryCode]; sandbox == nil {
			return account{}, refuse(problem.KYC4020, "there are no sandbox numbers for %s yet", profile.CountryCode)
		}
	case !profile.SMSEnabled():
		return account{}, refuse(problem.KYC4020, "SMS isn't enabled for this account on its tier")
	}
	pack, err := s.smsPack(profile.CountryCode)
	if err != nil {
		return account{}, err
	}
	zone, err := time.LoadLocation(profile.Timezone)
	if err != nil {
		return account{}, fmt.Errorf("app: the account's time zone %q: %w", profile.Timezone, err)
	}
	winZone, err := time.LoadLocation(pack.SendWindows.Promotional.Timezone)
	if err != nil {
		return account{}, fmt.Errorf("app: the pack's window zone: %w", err)
	}
	limits, err := s.loadLimits(ctx, tenant)
	if err != nil {
		return account{}, err
	}
	return account{
		tenant: tenant, profile: profile, pack: pack, zone: zone, winZone: winZone, limits: limits, now: s.Clock.Now(),
		env: env, sandbox: sandbox,
		window: domain.SendWindow{Start: pack.SendWindows.Promotional.Start, End: pack.SendWindows.Promotional.End},
	}, nil
}

// plan checks the number, its operator's route, the sender and the text
// (task 7.7), refusing with the first one's code.
func (s *Service) plan(acct account, to, sender, text string) (domain.Plan, error) {
	p, err := domain.PlanSMS(to, sender, text, acct.pack.SMS.SenderIDs, s.Routes)
	switch {
	case err == nil && acct.sandbox != nil:
		if _, ok := acct.sandbox.Lookup(p.Recipient.E164); !ok {
			return domain.Plan{}, refuse(problem.VAL4029, "a sandbox credential sends only to the reserved test numbers")
		}
		return p, nil
	case err == nil:
		return p, nil
	case errors.Is(err, domain.ErrInvalidRecipient):
		return p, refuse(problem.VAL4020, "the number isn't a mobile v4 can send to")
	case errors.Is(err, domain.ErrNoRoute):
		return p, refuse(problem.RTE6001, "no route is configured for this number's network")
	case errors.Is(err, domain.ErrSenderNotAllowed):
		return p, refuse(problem.RTE6020, "sender ID %q isn't one VASPRO sends on here", sender)
	case errors.Is(err, domain.ErrInvalidText):
		return p, refuse(problem.VAL4027, "the text is empty or needs more than 15 segments")
	}
	return p, err
}

// admit takes one planned message through consent, the send window, the
// rate, the limits and the hold, then stores it. Whatever it counted or
// held is given back if a later step fails.
func (s *Service) admit(ctx context.Context, acct account, c Caller, plan domain.Plan, consent adapters.Consent, req SendRequest) (Message, error) {
	if !consent.Allowed {
		return Message{}, refuse(problem.CMP4030, "the number can't receive this message: %s", consent.Reason)
	}
	outside := req.OutsideWindow
	if outside == "" {
		outside = domain.OutsideQueue
	}
	window, err := domain.DecideWindow(req.Purpose, acct.window, acct.winZone, acct.now, outside)
	if err != nil {
		return Message{}, err
	}
	if window.Refused {
		return Message{}, refuse(problem.CMP4030, "outside the country's hours for promotional messages")
	}
	rate, err := s.Ledger.RateFor(ctx, adapters.RateQuery{
		Tenant: acct.tenant, Country: acct.profile.CountryCode, Operator: plan.Route.V3Network, Variant: string(req.Purpose), At: acct.now,
	})
	if errors.Is(err, adapters.ErrNoRate) {
		return Message{}, refuse(problem.BAL4008, "no rate is set for SMS here")
	}
	if err != nil {
		return Message{}, fmt.Errorf("app: the rate: %w", err)
	}
	tokens, err := domain.MessageTokens(plan.Segments, rate)
	if err != nil {
		return Message{}, err
	}

	counters, err := acct.counters(domain.Send{
		Tenant: acct.tenant, APIClient: c.Client, SenderID: plan.SenderID, Messages: 1, Recipients: 1, Tokens: tokens,
	})
	if err != nil {
		return Message{}, err
	}
	applied, err := s.Limits.Apply(ctx, counters)
	if err != nil {
		return Message{}, err
	}
	if applied.Refused != nil {
		return Message{}, refuse(domain.LimitCode(*applied.Refused), "a limit on this account has been reached")
	}

	id, err := ids.New()
	if err != nil {
		s.release(ctx, counters)
		return Message{}, err
	}
	ref := adapters.HoldRef{Type: adapters.HoldMessage, ID: id}
	// A sandbox message holds sandbox money (XTS), as a live one holds
	// the account's own (task 8.2b).
	bought, err := s.Ledger.HoldTokens(ctx, adapters.TokenHold{
		Tenant: acct.tenant, Ref: ref, Currency: acct.walletCurrency(), Tokens: tokens,
		ExpiresAt: domain.HoldExpiry(acct.now, window.SendAfter, acct.pack.SMS.Validity),
	})
	if err != nil {
		s.release(ctx, counters)
		if errors.Is(err, adapters.ErrInsufficientTokens) {
			return Message{}, refuse(problem.BAL4002, "not enough SMS tokens; buy tokens or turn on auto-buy")
		}
		return Message{}, fmt.Errorf("app: holding tokens: %w", err)
	}

	status := store.MessagingMessageStatusAccepted
	if !window.SendAfter.IsZero() {
		status = store.MessagingMessageStatusQueued
	}
	row, ab, err := s.insert(ctx, acct.tenant, store.CreateMessageParams{
		ID: id, TenantID: acct.tenant, ClientRef: text(req.ClientRef),
		Recipient: text(plan.Recipient.E164), RecipientHash: s.recipientHash(plan.Recipient.E164),
		Network: text(plan.Route.V3Network), SenderID: plan.SenderID, Text: text(req.Text),
		Purpose: string(req.Purpose), Encoding: string(plan.Encoding), Segments: int32(plan.Segments), //nolint:gosec // 1–15
		Tokens: numeric(tokens), Status: status, SendAfter: timestamp(window.SendAfter),
		ExpiresAt: timestamp(domain.MessageExpiry(acct.now, window.SendAfter, acct.pack.SMS.Validity)), CreatedAt: acct.now,
		Environment: acct.env, ExplorerUserID: unlessZero(acct.explorer),
	}, warnings(counters, applied.Crossed, acct, time.Time{}), bought, acct.walletCurrency())
	if err != nil {
		s.release(ctx, counters)
		if rerr := s.Ledger.SettleHold(ctx, acct.tenant, ref, decimal.Zero, 0); rerr != nil {
			s.Logger.ErrorContext(ctx, "messaging: releasing a hold after a failed insert", "hold", id, "error", rerr)
		}
		return Message{}, err
	}
	m := toMessage(row)
	m.AutoBuy = ab
	return m, nil
}

// storeRejected stores a batch's refused message: rejected, with its
// code, nothing charged. A number that isn't valid is kept only as its
// hash (data model §11).
func (s *Service) storeRejected(ctx context.Context, acct account, plan domain.Plan, req SendRequest, r *Refused) (Message, error) {
	id, err := ids.New()
	if err != nil {
		return Message{}, err
	}
	enc, segments := domain.EncodingOf(req.Text), plan.Segments
	if segments == 0 {
		segments = domain.SegmentsFor(req.Text)
	}
	p := store.CreateMessageParams{
		ID: id, TenantID: acct.tenant, ClientRef: text(req.ClientRef), RecipientHash: s.recipientHash(req.To),
		SenderID: req.SenderID, Text: pgtype.Text{String: req.Text, Valid: true}, Purpose: string(req.Purpose),
		Encoding: string(enc), Segments: int32(segments), Tokens: numeric(decimal.Zero), //nolint:gosec // 1–15
		Status: store.MessagingMessageStatusRejected, ReasonCode: text(string(r.Code)),
		Billable: pgtype.Bool{Bool: false, Valid: true}, FinalAt: timestamp(acct.now), CreatedAt: acct.now,
		Environment: acct.env, ExplorerUserID: unlessZero(acct.explorer),
	}
	// A refusal before the plan was whole leaves it empty: the number is
	// read again, and kept whenever it's valid.
	if rcpt, err := domain.ParseRecipient(req.To); err == nil {
		p.Recipient, p.Network = text(rcpt.E164), text(string(rcpt.Network))
	}
	row, _, err := s.insert(ctx, acct.tenant, p, nil, nil, "")
	if err != nil {
		return Message{}, err
	}
	return toMessage(row), nil
}

// insert writes a message, its event (message.accepted, or
// message.rejected in a batch) and any limit warnings it crossed, in the
// tenant's transaction.
func (s *Service) insert(ctx context.Context, tenant uuid.UUID, p store.CreateMessageParams, warns []limitWarning, bought *adapters.AutoBuy, currency string) (store.MessagingMessage, *AutoBuy, error) {
	var (
		row store.MessagingMessage
		ab  *AutoBuy
	)
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if row, err = q.CreateMessage(ctx, p); err != nil {
			return err
		}
		if ab, err = recordAutoBuy(ctx, q, tenant, &row.ID, nil, bought, currency, row.CreatedAt); err != nil {
			return err
		}
		now := s.Clock.Now()
		if err := messageEvents(ctx, q, []uuid.UUID{row.ID}, now); err != nil {
			return err
		}
		return recordWarnings(ctx, q, warns, now)
	})
	if err != nil {
		return row, nil, fmt.Errorf("app: storing the message: %w", err)
	}
	return row, ab, nil
}

// release gives back what a send counted, logging rather than failing:
// the send has already failed for its own reason.
func (s *Service) release(ctx context.Context, counters []domain.Counter) {
	if err := s.Limits.Release(ctx, counters); err != nil {
		s.Logger.ErrorContext(ctx, "messaging: releasing counted limits", "error", err)
	}
}

// warnings is each of the client's limits a send crossed the warning
// level of, or passed as a soft limit, to record once per level and
// period (tier caps never warn). A campaign limit's period starts with
// its campaign (campaignStart; zero for a send that isn't a campaign's).
func warnings(counters []domain.Counter, crossed []domain.Crossing, acct account, campaignStart time.Time) []limitWarning {
	var out []limitWarning
	for _, x := range crossed {
		for _, c := range counters {
			if c.Key != x.Key || c.LimitID == uuid.Nil {
				continue
			}
			local := acct.now.In(acct.zone)
			day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
			switch c.Period {
			case domain.PeriodMonth:
				day = time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC)
			case domain.PeriodCampaign:
				s := campaignStart.In(acct.zone)
				day = time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)
			}
			for _, l := range acct.limits {
				if l.ID == c.LimitID {
					out = append(out, limitWarning{
						params: store.InsertLimitWarningParams{TenantID: acct.tenant, LimitID: c.LimitID, PeriodStart: pgtype.Date{Time: day, Valid: true}, Level: string(x.Level)},
						limit:  l,
					})
				}
			}
		}
	}
	return out
}

// counters is what a send moves: live, the client's limits and the tier's
// caps; sandbox, only the account's sandbox cap for the day (OQ-32).
// walletCurrency is the currency of the SMS wallet a send holds: the
// account's own, or sandbox money (XTS, task 8.2b).
func (a account) walletCurrency() string {
	if a.env == EnvSandbox {
		return sandboxCurrency
	}
	return a.profile.Currency
}

// sandboxCurrency is the ledger's sandbox money (data model §12).
const sandboxCurrency = "XTS"

func (a account) counters(send domain.Send) ([]domain.Counter, error) {
	if a.env == EnvSandbox {
		return []domain.Counter{domain.SandboxCounter(a.tenant, send.Messages, a.sandbox.DailyCap, a.now, a.zone)}, nil
	}
	return domain.Counters(a.limits, tierCaps(a.profile), send, a.now, a.zone)
}

func tierCaps(p adapters.TenantProfile) []domain.TierCap {
	out := make([]domain.TierCap, len(p.TierCaps))
	for i, c := range p.TierCaps {
		out[i] = domain.TierCap{Metric: c.Metric, Period: c.Period, Value: c.Value}
	}
	return out
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func timestamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: !t.IsZero()}
}

func numeric(d decimal.Decimal) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(d.String())
	return n
}

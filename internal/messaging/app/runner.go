package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// RunCampaigns works on due campaigns (task 7.11, data model §11, OQ-30),
// up to Runners at once, each under a session advisory lock so two
// replicas never run one campaign: a scheduled campaign is checked up
// front, then expanded a page at a time. It returns how many it moved
// on. One campaign's error is logged, never returned, so the others go.
func (s *Service) RunCampaigns(ctx context.Context) (int, error) {
	var due []store.ListDueCampaignsRow
	if err := s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		due, err = store.New(tx).ListDueCampaigns(ctx, store.ListDueCampaignsParams{
			Now: s.Clock.Now(), BatchSize: int32(s.Campaigns.Claim), //nolint:gosec // a configured claim
		})
		return err
	}); err != nil {
		return 0, fmt.Errorf("app: listing due campaigns: %w", err)
	}
	var moved atomic.Int64
	slots := make(chan struct{}, s.Campaigns.Runners)
	var wg sync.WaitGroup
	for _, d := range due {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			ok, err := s.withCampaignLock(ctx, d.ID, func() (bool, error) { return s.runCampaign(ctx, d.TenantID, d.ID) })
			if err != nil {
				s.Logger.ErrorContext(ctx, "messaging: running a campaign", "campaign_id", d.ID, "tenant_id", d.TenantID, "error", err)
			}
			if ok {
				moved.Add(1)
			}
		}()
	}
	wg.Wait()
	return int(moved.Load()), nil
}

// withCampaignLock runs fn holding the campaign's advisory lock on one
// connection; if another runner holds it, it does nothing. The lock ends
// with the session, so a runner that dies releases it.
func (s *Service) withCampaignLock(ctx context.Context, id uuid.UUID, fn func() (bool, error)) (bool, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	q := store.New(conn)
	locked, err := q.TryLockCampaign(ctx, id)
	if err != nil || !locked {
		return false, err
	}
	defer func() {
		if _, err := q.UnlockCampaign(context.WithoutCancel(ctx), id); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	return fn()
}

// run is one campaign's runner state.
type run struct {
	s     *Service
	camp  store.MessagingCampaign
	acct  account
	rates map[string]decimal.Decimal // by v3 network; zero: no rate
}

func (s *Service) runCampaign(ctx context.Context, tenant, id uuid.UUID) (bool, error) {
	camp, err := s.campaignRow(ctx, tenant, id)
	if err != nil || (camp.Status != "scheduled" && camp.Status != "expanding") {
		return false, err
	}
	acct, err := s.loadAccount(ctx, tenant, camp.Environment)
	var refused *Refused
	if errors.As(err, &refused) {
		return true, s.stopCampaign(ctx, camp, refused.Code)
	}
	if err != nil {
		return false, err
	}
	r := &run{s: s, camp: camp, acct: acct, rates: map[string]decimal.Decimal{}}
	if camp.Status == "scheduled" {
		planned, code, err := r.upfront(ctx)
		if err != nil {
			return false, err
		}
		if code != "" {
			return true, s.stopCampaign(ctx, camp, code)
		}
		if err := r.start(ctx, planned); err != nil {
			return false, err
		}
		if planned == 0 {
			return true, r.finish(ctx, nil, "")
		}
	}
	return r.expand(ctx)
}

func (s *Service) campaignRow(ctx context.Context, tenant, id uuid.UUID) (store.MessagingCampaign, error) {
	var row store.MessagingCampaign
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetCampaign(ctx, id)
		return err
	})
	return row, err
}

// stopCampaign ends a campaign that can't go on: one not started fails
// with nothing sent; one expanding stops there, its messages carrying on.
func (s *Service) stopCampaign(ctx context.Context, c store.MessagingCampaign, code problem.Code) error {
	now := s.Clock.Now()
	s.Logger.InfoContext(ctx, "messaging: a campaign stopped", "campaign_id", c.ID, "tenant_id", c.TenantID, "reason", code)
	return s.Pool.WithTenantTx(ctx, c.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if c.Status == "scheduled" {
			err = q.FailCampaign(ctx, store.FailCampaignParams{ID: c.ID, ReasonCode: text(string(code)), At: now})
		} else {
			err = q.FinishExpanding(ctx, store.FinishExpandingParams{ID: c.ID, ReasonCode: text(string(code)), At: now})
		}
		if err != nil {
			return err
		}
		return s.releaseUpload(ctx, q, c, now)
	})
}

// rate is the client's tokens per segment for a network's messages.
func (r *run) rate(ctx context.Context, network string) (decimal.Decimal, error) {
	if v, ok := r.rates[network]; ok {
		return v, nil
	}
	v, err := r.s.Ledger.RateFor(ctx, adapters.RateQuery{
		Tenant: r.acct.tenant, Country: r.acct.profile.CountryCode, Operator: network, Variant: r.camp.Purpose, At: r.acct.now,
	})
	if errors.Is(err, adapters.ErrNoRate) {
		v, err = decimal.Zero, nil
	}
	if err != nil {
		return decimal.Zero, fmt.Errorf("app: the rate for %s: %w", network, err)
	}
	r.rates[network] = v
	return v, nil
}

// upfront is the one up-front check (OQ-30): the audience's size, at the
// highest rate among the networks a campaign can reach, against the
// balance and the hard limits' room. It returns the recipients to expand,
// or the code the campaign fails with.
func (r *run) upfront(ctx context.Context) (int64, problem.Code, error) {
	count, code, err := r.count(ctx)
	if err != nil || code != "" {
		return 0, code, err
	}
	highest := decimal.Zero
	for _, n := range r.s.Routes.Configured() {
		route, err := r.s.Routes.For(n)
		if err != nil {
			return 0, "", err
		}
		v, err := r.rate(ctx, route.V3Network)
		if err != nil {
			return 0, "", err
		}
		highest = decimal.Max(highest, v)
	}
	if !highest.IsPositive() {
		return 0, problem.BAL4008, nil
	}
	each, err := domain.MessageTokens(int(r.camp.Segments), highest)
	if err != nil {
		return 0, "", err
	}
	// A sandbox campaign isn't checked for tokens up front: its wallet's
	// auto-buy (from the monthly credit) fills each batch's hold, and a
	// batch that can't be paid stops the campaign there, BAL-4002 (task
	// 8.2b). Its cap still binds.
	available := each.Mul(decimal.NewFromInt(count))
	if r.acct.env == EnvLive {
		if available, err = r.s.Ledger.AvailableTokens(ctx, r.acct.tenant, r.acct.profile.Currency); err != nil {
			return 0, "", fmt.Errorf("app: reading the balance: %w", err)
		}
	}
	counters, err := r.acct.counters(r.send(1, each))
	if err != nil {
		return 0, "", err
	}
	current, err := r.s.Limits.Current(ctx, counters)
	if err != nil {
		return 0, "", err
	}
	room, by := domain.Headroom(counters, current)
	in := domain.Upfront{Recipients: count, TokensEach: each, Available: available, LimitRoom: room,
		OnShortfall: domain.ShortfallPolicy(r.camp.OnShortfall)}
	if by != nil {
		in.LimitCode = domain.LimitCode(*by)
	}
	d, err := domain.DecideUpfront(in)
	if err != nil {
		return 0, "", err
	}
	return d.Planned, d.Fail, nil
}

// count is the audience's size: contacts' count with consent applied, or
// an upload's valid rows.
func (r *run) count(ctx context.Context) (int64, problem.Code, error) {
	if domain.AudienceType(r.camp.AudienceType) == domain.AudienceUpload {
		var u store.MessagingUpload
		err := r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			u, err = store.New(tx).GetUpload(ctx, r.camp.AudienceID)
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, problem.VAL4003, nil
		}
		if err != nil {
			return 0, "", err
		}
		if u.Status != "ready" || u.DeletedAt.Valid || r.s.Uploads == nil {
			return 0, problem.VAL4028, nil
		}
		return int64(u.RowsValid.Int32), "", nil
	}
	n, err := r.s.Contacts.CountAudience(ctx, r.acct.tenant, r.audience(), r.camp.Purpose)
	if code := audienceCode(err); code != "" {
		return 0, code, nil
	}
	return n, "", err
}

func (r *run) audience() adapters.Audience {
	if domain.AudienceType(r.camp.AudienceType) == domain.AudienceSegment {
		return adapters.Audience{SegmentID: r.camp.AudienceID}
	}
	return adapters.Audience{GroupID: r.camp.AudienceID}
}

// audienceCode is the code for a group or segment that's gone or can't
// be used.
func audienceCode(err error) problem.Code {
	switch {
	case errors.Is(err, adapters.ErrAudienceNotFound):
		return problem.VAL4003
	case errors.Is(err, adapters.ErrAudienceInvalid):
		return problem.VAL4025
	}
	return ""
}

func (r *run) send(n int64, tokens decimal.Decimal) domain.Send {
	return domain.Send{
		Tenant: r.acct.tenant, APIClient: r.camp.ApiClientID.Bytes, Campaign: r.camp.ID, SenderID: r.camp.SenderID,
		Messages: n, Recipients: n, Tokens: tokens,
	}
}

func (r *run) start(ctx context.Context, planned int64) error {
	now := r.s.Clock.Now()
	return r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.StartCampaign(ctx, store.StartCampaignParams{ID: r.camp.ID, Planned: pgtype.Int4{Int32: int32(planned), Valid: true}, At: now}); err != nil { //nolint:gosec // at most the audience
			return err
		}
		var err error
		r.camp, err = q.GetCampaign(ctx, r.camp.ID)
		return err
	})
}

// finish ends expansion: with no code, every recipient read or the plan
// reached; with one, stopped early. The upload's file then has 2 days.
func (r *run) finish(ctx context.Context, q *store.Queries, code problem.Code) error {
	now := r.s.Clock.Now()
	do := func(q *store.Queries) error {
		if err := q.FinishExpanding(ctx, store.FinishExpandingParams{ID: r.camp.ID, ReasonCode: text(string(code)), At: now}); err != nil {
			return err
		}
		return r.s.releaseUpload(ctx, q, r.camp, now)
	}
	if q != nil {
		return do(q)
	}
	return r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error { return do(store.New(tx)) })
}

// source is where a campaign's recipients come from, a page at a time.
type source interface {
	next(ctx context.Context, n int) (sourcePage, error)
	close()
}

type sourcePage struct {
	numbers []string // as given: E.164 from contacts, the file's cell otherwise
	blocked int64    // contacts' blocked by consent, counted as rejected
	cursor  string   // where the next page starts
	last    bool
	consent bool // consent still to be checked (a file)
}

type audienceSource struct{ stream adapters.AudienceStream }

func (a audienceSource) next(context.Context, int) (sourcePage, error) {
	p, err := a.stream.Next()
	if errors.Is(err, io.EOF) {
		return sourcePage{last: true}, nil
	}
	if err != nil {
		return sourcePage{}, err
	}
	out := sourcePage{numbers: p.Numbers, cursor: p.Next, last: p.Last}
	for _, v := range p.Blocked {
		out.blocked += v
	}
	return out, nil
}

func (a audienceSource) close() { a.stream.Close() }

type fileSource struct {
	rows   *recipientRows
	closer func()
}

func (f fileSource) next(_ context.Context, n int) (sourcePage, error) {
	out := sourcePage{consent: true}
	for len(out.numbers) < n {
		number, err := f.rows.next()
		if errors.Is(err, io.EOF) {
			out.last = true
			break
		}
		if err != nil {
			return sourcePage{}, err
		}
		out.numbers = append(out.numbers, number)
	}
	out.cursor = strconv.Itoa(f.rows.read)
	return out, nil
}

func (f fileSource) close() { f.closer() }

func (r *run) open(ctx context.Context) (source, error) {
	cursor := r.camp.ExpandCursor.String
	if domain.AudienceType(r.camp.AudienceType) != domain.AudienceUpload {
		stream, err := r.s.Contacts.ExpandAudience(ctx, r.acct.tenant, r.audience(), r.camp.Purpose, cursor, r.s.Campaigns.PageSize)
		if err != nil {
			return nil, err
		}
		return audienceSource{stream}, nil
	}
	if r.s.Uploads == nil {
		return nil, errNoUploads
	}
	var u store.MessagingUpload
	if err := r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		u, err = store.New(tx).GetUpload(ctx, r.camp.AudienceID)
		return err
	}); err != nil {
		return nil, err
	}
	skip := 0
	if cursor != "" {
		var err error
		if skip, err = strconv.Atoi(cursor); err != nil {
			return nil, fmt.Errorf("app: campaign %s's file cursor %q", r.camp.ID, cursor)
		}
	}
	rows, closer, err := r.s.openRecipients(ctx, u.ObjectKey, u.ContentType, skip)
	if err != nil {
		return nil, err
	}
	return fileSource{rows: rows, closer: closer}, nil
}

var errNoUploads = errors.New("app: recipient uploads aren't configured")

// expand reads the audience a page at a time from where it stopped, each
// page becoming its messages, a hand-off batch and its hold. It waits for
// the pace (at most InlineWait, else it gives the campaign back with its
// next_batch_at), pauses a promotional campaign outside the window until
// it opens, and stops when the audience or the plan runs out, a hold or
// limit is refused, or the campaign was cancelled.
func (r *run) expand(ctx context.Context) (bool, error) {
	src, err := r.open(ctx)
	if code := audienceCode(err); code != "" {
		return true, r.finish(ctx, nil, code)
	}
	if err != nil {
		return false, err
	}
	defer src.close()
	next := r.camp.NextBatchAt.Time
	moved := false
	for {
		if err := ctx.Err(); err != nil {
			return moved, err
		}
		now := r.s.Clock.Now()
		if domain.Purpose(r.camp.Purpose) == domain.Promotional {
			opening, inside, err := domain.NextSendTime(r.acct.window, r.acct.winZone, now)
			if err != nil {
				return moved, err
			}
			if !inside {
				return true, r.pause(ctx, opening)
			}
		}
		if wait := next.Sub(now); !next.IsZero() && wait > 0 {
			if r.s.Campaigns.InlineWait < 0 || wait > r.s.Campaigns.InlineWait {
				return moved, nil
			}
			select {
			case <-ctx.Done():
				return moved, ctx.Err()
			case <-time.After(wait):
			}
		}
		page, err := src.next(ctx, r.s.Campaigns.PageSize)
		if code := audienceCode(err); code != "" {
			return true, r.finish(ctx, nil, code)
		}
		if err != nil {
			return moved, err
		}
		done, at, err := r.page(ctx, page)
		if err != nil {
			return moved, err
		}
		moved = true
		if done {
			return true, nil
		}
		next = at
	}
}

func (r *run) pause(ctx context.Context, until time.Time) error {
	now := r.s.Clock.Now()
	return r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
		return store.New(tx).PauseCampaign(ctx, store.PauseCampaignParams{ID: r.camp.ID, NextBatchAt: until, At: now})
	})
}

// pageRow is one message of a page, as InsertCampaignMessages reads it.
type pageRow struct {
	ID            uuid.UUID  `json:"id"`
	BatchID       *uuid.UUID `json:"batch_id"`
	Recipient     *string    `json:"recipient"`
	RecipientHash string     `json:"recipient_hash"`
	Network       *string    `json:"network"`
	Tokens        string     `json:"tokens"`
	Status        string     `json:"status"`
	ReasonCode    *string    `json:"reason_code"`
	hash          []byte
}

// build turns a page's numbers into its messages, in order: each checked
// (the number and its route), deduplicated within the page and against
// the campaign, consent applied for a file, rated, and accepted until the
// plan is reached. It returns the rows, their tokens and whether the plan
// was reached.
func (r *run) build(ctx context.Context, page sourcePage) ([]pageRow, decimal.Decimal, bool, error) {
	type item struct {
		row  pageRow
		plan domain.Plan
		err  error
		rcpt domain.Recipient // read again: a refused plan is empty
	}
	items := make([]item, 0, len(page.numbers))
	seen := map[string]bool{}
	var hashes [][]byte
	for _, number := range page.numbers {
		plan, err := r.s.plan(r.acct, number, r.camp.SenderID, r.camp.Text.String)
		key := number
		rcpt, perr := domain.ParseRecipient(number)
		if perr == nil {
			key = rcpt.E164
		}
		h := r.s.recipientHash(key)
		if seen[string(h)] {
			continue
		}
		seen[string(h)] = true
		hashes = append(hashes, h)
		items = append(items, item{row: pageRow{RecipientHash: hex.EncodeToString(h), hash: h}, plan: plan, err: err, rcpt: rcpt})
	}
	existing := map[string]bool{}
	if len(hashes) > 0 {
		err := r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
			found, err := store.New(tx).ExistingCampaignRecipients(ctx, store.ExistingCampaignRecipientsParams{CampaignID: uuidOf(r.camp.ID), Hashes: hashes})
			for _, h := range found {
				existing[string(h)] = true
			}
			return err
		})
		if err != nil {
			return nil, decimal.Zero, false, err
		}
	}
	consent := map[string]adapters.Consent{}
	if page.consent {
		var numbers []string
		for _, it := range items {
			if it.err == nil && !existing[string(it.row.hash)] {
				numbers = append(numbers, it.plan.Recipient.E164)
			}
		}
		if len(numbers) > 0 {
			answers, err := r.s.Contacts.CheckConsent(ctx, r.acct.tenant, r.camp.Purpose, numbers)
			if err != nil {
				return nil, decimal.Zero, false, fmt.Errorf("app: checking consent: %w", err)
			}
			for i, a := range answers {
				consent[numbers[i]] = a
			}
		}
	}
	remaining := int64(r.camp.Planned.Int32) - int64(r.camp.Accepted)
	var rows []pageRow
	total := decimal.Zero
	accepted := int64(0)
	for _, it := range items {
		if existing[string(it.row.hash)] {
			continue
		}
		if accepted == remaining {
			return rows, total, true, nil
		}
		id, err := ids.New()
		if err != nil {
			return nil, decimal.Zero, false, err
		}
		row := it.row
		row.ID, row.Tokens, row.Status = id, "0", string(domain.StatusRejected)
		if rcpt := it.rcpt; rcpt.E164 != "" {
			number, network := rcpt.E164, string(rcpt.Network)
			row.Recipient, row.Network = &number, &network
		}
		code := r.reject(ctx, it.plan, it.err, consent, page.consent)
		var tokens decimal.Decimal
		if code == "" {
			rate, err := r.rate(ctx, it.plan.Route.V3Network)
			if err != nil {
				return nil, decimal.Zero, false, err
			}
			if !rate.IsPositive() {
				code = problem.BAL4008
			} else if tokens, err = domain.MessageTokens(it.plan.Segments, rate); err != nil {
				return nil, decimal.Zero, false, err
			}
		}
		if code != "" {
			c := string(code)
			row.ReasonCode = &c
			if code == problem.VAL4020 {
				row.Recipient, row.Network = nil, nil
			}
			rows = append(rows, row)
			continue
		}
		row.Status, row.Tokens = string(domain.StatusAccepted), tokens.String()
		total = total.Add(tokens)
		accepted++
		rows = append(rows, row)
	}
	return rows, total, accepted == remaining && remaining > 0, nil
}

// reject is a recipient's refusal code, or "" when it may be sent to.
func (r *run) reject(_ context.Context, plan domain.Plan, err error, consent map[string]adapters.Consent, checked bool) problem.Code {
	var refused *Refused
	if errors.As(err, &refused) {
		return refused.Code
	}
	if checked && !consent[plan.Recipient.E164].Allowed {
		return problem.CMP4030
	}
	return ""
}

// page stores one page: its accepted messages counted against the limits,
// held as one batch, and stored with its rejected ones and the cursor, in
// one transaction holding the campaign. A refused hold or limit, or a
// cancellation seen in that transaction, stores nothing and gives back
// what was counted or held. It returns whether expansion ended, and when
// the next batch may go.
func (r *run) page(ctx context.Context, page sourcePage) (bool, time.Time, error) {
	rows, total, reached, err := r.build(ctx, page)
	if err != nil {
		return false, time.Time{}, err
	}
	now := r.s.Clock.Now()
	var accepted []int
	for i, row := range rows {
		if row.Status == string(domain.StatusAccepted) {
			accepted = append(accepted, i)
		}
	}
	var batchID uuid.UUID
	var bought *adapters.AutoBuy // what the batch's hold bought first (task 8.2b)
	var counters []domain.Counter
	var crossed []domain.Crossing
	if n := int64(len(accepted)); n > 0 {
		if counters, err = r.acct.counters(r.send(n, total)); err != nil {
			return false, time.Time{}, err
		}
		applied, err := r.s.Limits.Apply(ctx, counters)
		if err != nil {
			return false, time.Time{}, err
		}
		if applied.Refused != nil {
			return true, time.Time{}, r.finish(ctx, nil, domain.LimitCode(*applied.Refused))
		}
		crossed = applied.Crossed
		if batchID, err = ids.New(); err != nil {
			r.s.release(ctx, counters)
			return false, time.Time{}, err
		}
		bought, err = r.s.Ledger.HoldTokens(ctx, adapters.TokenHold{
			Tenant: r.acct.tenant, Ref: adapters.HoldRef{Type: adapters.HoldBatch, ID: batchID}, Currency: r.acct.walletCurrency(),
			Tokens: total, ExpiresAt: domain.HoldExpiry(now, time.Time{}, r.acct.pack.SMS.Validity),
		})
		if errors.Is(err, adapters.ErrInsufficientTokens) {
			r.s.release(ctx, counters)
			return true, time.Time{}, r.finish(ctx, nil, problem.BAL4002)
		}
		if err != nil {
			r.s.release(ctx, counters)
			return false, time.Time{}, fmt.Errorf("app: holding a batch's tokens: %w", err)
		}
		for _, i := range accepted {
			rows[i].BatchID = &batchID
		}
	}
	done := reached || page.last
	var nextAt time.Time
	if len(accepted) > 0 && !done {
		nextAt = domain.NextBatchAt(now, int(r.camp.Pace))
	}
	cancelled := false
	err = r.s.Pool.WithTenantTx(ctx, r.acct.tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		cur, err := q.GetCampaignForUpdate(ctx, r.camp.ID)
		if err != nil {
			return err
		}
		if cur.Status != "expanding" {
			cancelled = true
			return nil
		}
		if len(accepted) > 0 {
			if _, err := q.CreateHandoffBatch(ctx, store.CreateHandoffBatchParams{
				ID: batchID, TenantID: r.acct.tenant, CampaignID: r.camp.ID, Messages: int32(len(accepted)), //nolint:gosec // at most a page
				Tokens: numeric(total), Status: "held",
			}); err != nil {
				return err
			}
			if _, err := recordAutoBuy(ctx, q, r.acct.tenant, nil, &batchID, bought, r.acct.walletCurrency(), now); err != nil {
				return err
			}
		}
		if len(rows) > 0 {
			body, err := json.Marshal(rows)
			if err != nil {
				return err
			}
			stored, err := q.InsertCampaignMessages(ctx, store.InsertCampaignMessagesParams{
				TenantID: r.acct.tenant, CampaignID: uuidOf(r.camp.ID), SenderID: r.camp.SenderID, Text: r.camp.Text,
				Purpose: r.camp.Purpose, Encoding: r.camp.Encoding, Segments: r.camp.Segments, At: now, Environment: r.camp.Environment,
				ExpiresAt: domain.MessageExpiry(now, time.Time{}, r.acct.pack.SMS.Validity), Rows: body,
			})
			if err != nil {
				return err
			}
			if len(stored) != len(rows) {
				return fmt.Errorf("app: stored %d of a page's %d messages", len(stored), len(rows))
			}
			if err := messageEvents(ctx, q, stored, now); err != nil {
				return err
			}
		}
		rejected := int32(len(rows)-len(accepted)) + int32(page.blocked) //nolint:gosec // at most a page
		if err := q.RecordCampaignPage(ctx, store.RecordCampaignPageParams{
			ID: r.camp.ID, Recipients: int32(len(rows)) + int32(page.blocked), Accepted: int32(len(accepted)), Rejected: rejected, //nolint:gosec // at most a page
			Cursor: text(page.cursor), NextBatchAt: timestamp(nextAt), At: now,
		}); err != nil {
			return err
		}
		if err := recordWarnings(ctx, q, warnings(counters, crossed, r.acct, r.camp.StartedAt.Time), now); err != nil {
			return err
		}
		if done {
			if err := r.finish(ctx, q, ""); err != nil {
				return err
			}
		}
		r.camp, err = q.GetCampaign(ctx, r.camp.ID)
		return err
	})
	if err != nil || cancelled {
		r.s.release(ctx, counters)
		if batchID != uuid.Nil && r.acct.env == EnvLive {
			if rerr := r.s.Ledger.SettleHold(ctx, r.acct.tenant, adapters.HoldRef{Type: adapters.HoldBatch, ID: batchID}, decimal.Zero, 0); rerr != nil {
				r.s.Logger.ErrorContext(ctx, "messaging: releasing a batch's hold after a failed page", "batch_id", batchID, "error", rerr)
			}
		}
		if err != nil {
			return false, time.Time{}, fmt.Errorf("app: storing a campaign page: %w", err)
		}
		return true, time.Time{}, nil
	}
	return done, nextAt, nil
}

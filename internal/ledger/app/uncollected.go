package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/store"
)

// uncollectedReviewRole lists uncollected charges across clients for
// staff (task 11.7).
const uncollectedReviewRole = "ledger_uncollected_review"

// An uncollected charge's statuses (task 11.7, data model §5).
const (
	ChargeOpen              = "open"
	ChargeCollected         = "collected"
	ChargeWriteOffRequested = "write_off_requested"
	ChargeWrittenOff        = "written_off"
)

// lateCharges counts captures after expiry by outcome: captured_late or
// uncollected (alerts are rules on this, as on the log lines).
var lateCharges = func() metric.Int64Counter {
	c, _ := otel.Meter("ledger").Int64Counter("ledger.captures.late",
		metric.WithDescription("Captures of expired token holds, by outcome"))
	return c
}()

func countLate(outcome string) {
	if lateCharges != nil {
		lateCharges.Add(context.Background(), 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}

// UncollectedCharge is a charge as staff see it, with its changes when
// read one at a time.
type UncollectedCharge struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	AccountID     uuid.UUID
	HoldID        uuid.UUID
	Tokens        decimal.Decimal
	Events        int64
	Status        string
	CreatedAt     time.Time
	CollectedAt   *time.Time
	RequestedBy   *uuid.UUID
	RequestReason string
	DecidedBy     *uuid.UUID
	DecidedAt     *time.Time
	Changes       []UncollectedChange
}

// UncollectedChange is one line of a charge's audit trail.
type UncollectedChange struct {
	Change string
	From   string
	To     string
	Actor  *uuid.UUID
	Reason string
	At     time.Time
}

// UncollectedFilter narrows staff's queue.
type UncollectedFilter struct {
	TenantID *uuid.UUID
	Status   string
	Cursor   string
	Limit    int
}

// UncollectedPage is a page of the queue, oldest first.
type UncollectedPage struct {
	Charges    []UncollectedCharge
	NextCursor string
}

// CollectionSummary is what a collection run did.
type CollectionSummary struct {
	Collected int
	Failed    int
}

// captureExpiredInTx captures an expired token hold (task 11.7): late,
// if the wallet's available tokens still cover it, else as an
// uncollected charge. A repeat answers what the first did.
func (s *Service) captureExpiredInTx(ctx context.Context, tx pgx.Tx, hold store.LedgerHold, acct store.LedgerAccount, req CaptureRequest) (HoldResult, error) {
	q := store.New(tx)
	if req.CapturedMinor != 0 || req.Events < 0 {
		return HoldResult{}, fmt.Errorf("%w: capture a token hold in tokens", ErrValidation)
	}
	used, events := domain.MicroTokens(req.CapturedTokens), max(req.Events, 1)
	if existing, err := q.GetUncollectedChargeByHold(ctx, hold.ID); err == nil {
		if !toDecimal(existing.Tokens).Equal(req.CapturedTokens) || existing.Events != events {
			return HoldResult{}, fmt.Errorf("%w: already recorded uncollected for %s tokens", domain.ErrHoldState, toDecimal(existing.Tokens))
		}
		return HoldResult{Hold: holdView(hold), Replayed: true, Outcome: OutcomeUncollected, UncollectedChargeID: &existing.ID}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return HoldResult{}, err
	}
	if _, err := lockBalances(ctx, q, []uuid.UUID{acct.ID}); err != nil {
		return HoldResult{}, err
	}
	available, err := walletAvailable(ctx, q, acct.ID)
	if err != nil {
		return HoldResult{}, err
	}
	change, covered, err := domain.CaptureLate(domainHold(hold), used, domain.MicroTokens(available))
	if errors.Is(err, domain.ErrInvalidHold) {
		return HoldResult{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if err != nil {
		return HoldResult{}, err
	}
	tenant := uuid.UUID(acct.TenantID.Bytes)
	if covered {
		hold, err = s.captureLate(ctx, tx, hold, acct, change, events)
		if err != nil {
			return HoldResult{}, err
		}
		s.log.ErrorContext(ctx, "ledger: an expired hold was captured late", "alert", "ledger_late_capture",
			"tenant_id", tenant, "hold_id", hold.ID, "reference_type", hold.ReferenceType)
		countLate(OutcomeCapturedLate)
		return HoldResult{Hold: holdView(hold), Outcome: OutcomeCapturedLate}, nil
	}
	id, err := ids.New()
	if err != nil {
		return HoldResult{}, err
	}
	now := s.clk.Now()
	charge, err := q.CreateUncollectedCharge(ctx, store.CreateUncollectedChargeParams{
		ID: id, TenantID: tenant, AccountID: acct.ID, HoldID: hold.ID,
		Tokens: toNumeric(req.CapturedTokens), Events: events, CreatedAt: now,
	})
	if err != nil {
		return HoldResult{}, fmt.Errorf("app: recording the uncollected charge: %w", err)
	}
	if err := s.chargeChanged(ctx, tx, charge, acct, "recorded", "", nil, ""); err != nil {
		return HoldResult{}, err
	}
	s.log.ErrorContext(ctx, "ledger: an expired hold's capture couldn't be covered; recorded uncollected", "alert", "ledger_uncollected_charge",
		"tenant_id", tenant, "hold_id", hold.ID, "charge_id", charge.ID, "reference_type", hold.ReferenceType)
	countLate(OutcomeUncollected)
	return HoldResult{Hold: holdView(hold), Outcome: OutcomeUncollected, UncollectedChargeID: &charge.ID}, nil
}

// captureLate holds the tokens again and captures them, unsettled, so
// settlement posts them; the caller holds the balance's lock and has
// checked they're covered.
func (s *Service) captureLate(ctx context.Context, tx pgx.Tx, hold store.LedgerHold, acct store.LedgerAccount, change domain.HoldChange, events int64) (store.LedgerHold, error) {
	q := store.New(tx)
	hold.CapturedEvents = pgtype.Int8{Int64: events, Valid: true}
	hold, err := applyHoldChange(ctx, q, hold, change, s.clk.Now())
	if err != nil {
		return hold, err
	}
	if err := q.MarkHoldCapturedLate(ctx, hold.ID); err != nil {
		return hold, err
	}
	hold.CapturedLate = true
	return hold, s.reviewAlert(ctx, tx, acct, domain.AlertLowered)
}

// collectWallet collects the wallet's charges oldest first while its
// available tokens cover them; the caller holds the balance's lock. A
// charge awaiting a write-off is collected all the same, and its request
// voided.
func (s *Service) collectWallet(ctx context.Context, tx pgx.Tx, acct store.LedgerAccount) (int, error) {
	q := store.New(tx)
	charges, err := q.LockCollectableCharges(ctx, acct.ID)
	if err != nil || len(charges) == 0 {
		return 0, err
	}
	collected := 0
	for _, c := range charges {
		available, err := walletAvailable(ctx, q, acct.ID)
		if err != nil {
			return collected, err
		}
		hold, err := q.LockHold(ctx, c.HoldID)
		if err != nil {
			return collected, err
		}
		change, covered, err := domain.CaptureLate(domainHold(hold), domain.MicroTokens(toDecimal(c.Tokens)), domain.MicroTokens(available))
		if err != nil {
			return collected, fmt.Errorf("app: collecting charge %s: %w", c.ID, err)
		}
		if !covered {
			break // oldest first: a newer one waits its turn
		}
		if _, err := s.captureLate(ctx, tx, hold, acct, change, c.Events); err != nil {
			return collected, err
		}
		from := c.Status
		now := s.clk.Now()
		c.Status, c.CollectedAt = ChargeCollected, pgtype.Timestamptz{Time: now, Valid: true}
		if err := updateCharge(ctx, q, c); err != nil {
			return collected, err
		}
		if from == ChargeWriteOffRequested {
			if err := addChange(ctx, q, c, "write_off_voided", from, nil, "collected first", now); err != nil {
				return collected, err
			}
		}
		if err := s.chargeChanged(ctx, tx, c, acct, "collected", from, nil, ""); err != nil {
			return collected, err
		}
		collected++
	}
	return collected, nil
}

// collectAfterPurchase collects the wallet's charges after its tokens
// were bought, in the purchase's transaction.
func (s *Service) collectAfterPurchase(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, key domain.AccountKey) error {
	q := store.New(tx)
	acct, err := resolveClientAccount(ctx, q, tenant, key)
	if err != nil {
		return err
	}
	if _, err := lockBalances(ctx, q, []uuid.UUID{acct.ID}); err != nil {
		return err
	}
	_, err = s.collectWallet(ctx, tx, acct)
	return err
}

// CollectUncollected collects every wallet's charges its tokens now
// cover, run after each settlement window: found across clients as
// ledger_settlement, each wallet in its tenant's transaction; one that
// fails is logged and tried next run.
func (s *Service) CollectUncollected(ctx context.Context) (CollectionSummary, error) {
	var sum CollectionSummary
	var wallets []store.ListCollectableWalletsRow
	err := s.pool.WithRoleTx(ctx, settlementRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		wallets, err = store.New(tx).ListCollectableWallets(ctx)
		return err
	})
	if err != nil {
		return sum, fmt.Errorf("app: finding charges to collect: %w", err)
	}
	for _, w := range wallets {
		err := s.pool.WithTenantTx(ctx, w.TenantID, func(ctx context.Context, tx pgx.Tx) error {
			q := store.New(tx)
			acct, err := q.GetAccount(ctx, w.AccountID)
			if err != nil {
				return err
			}
			if _, err := lockBalances(ctx, q, []uuid.UUID{acct.ID}); err != nil {
				return err
			}
			n, err := s.collectWallet(ctx, tx, acct)
			sum.Collected += n
			return err
		})
		if err != nil {
			sum.Failed++
			s.log.ErrorContext(ctx, "ledger: collecting a wallet's charges failed; tried next run", "tenant_id", w.TenantID, "account_id", w.AccountID, "error", err)
		}
	}
	return sum, nil
}

// ListUncollected is finance's queue across clients, oldest first, read
// as ledger_uncollected_review.
func (s *Service) ListUncollected(ctx context.Context, staffID uuid.UUID, f UncollectedFilter) (UncollectedPage, error) {
	if err := s.requireStaff(ctx, staffID); err != nil {
		return UncollectedPage{}, err
	}
	limit := f.Limit
	if limit == 0 {
		limit = defaultPricePage
	}
	if limit < 1 || limit > maxPricePage {
		return UncollectedPage{}, fmt.Errorf("%w: limit is 1 to %d", ErrValidation, maxPricePage)
	}
	switch f.Status {
	case "", ChargeOpen, ChargeCollected, ChargeWriteOffRequested, ChargeWrittenOff:
	default:
		return UncollectedPage{}, fmt.Errorf("%w: unknown status %q", ErrValidation, f.Status)
	}
	params := store.ListUncollectedPageParams{TenantID: pgUUID(f.TenantID), Status: text(f.Status), MaxRows: int32(limit + 1)} //nolint:gosec // limit is at most maxPricePage
	if f.Cursor != "" {
		after, err := decodePriceCursor(f.Cursor)
		if err != nil {
			return UncollectedPage{}, err
		}
		params.After = pgUUID(&after)
	}
	var rows []store.LedgerUncollectedCharge
	err := s.pool.WithRoleTx(ctx, uncollectedReviewRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListUncollectedPage(ctx, params)
		return err
	})
	if err != nil {
		return UncollectedPage{}, fmt.Errorf("app: listing uncollected charges: %w", err)
	}
	var page UncollectedPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.NextCursor = base64.RawURLEncoding.EncodeToString(rows[limit-1].ID[:])
	}
	for _, r := range rows {
		page.Charges = append(page.Charges, chargeView(r))
	}
	return page, nil
}

// RequestWriteOff is the maker's step: staff with a fresh step-up and a
// reason ask to write off an open charge.
func (s *Service) RequestWriteOff(ctx context.Context, staffID, sessionID, chargeID uuid.UUID, reason string) (UncollectedCharge, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return UncollectedCharge{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	return s.decideCharge(ctx, staffID, sessionID, chargeID, func(c *store.LedgerUncollectedCharge, now time.Time) (string, error) {
		if c.Status != ChargeOpen {
			return "", fmt.Errorf("%w: the charge is %s", ErrChargeDecided, c.Status)
		}
		c.Status = ChargeWriteOffRequested
		c.RequestedBy, c.RequestReason = pgtype.UUID{Bytes: staffID, Valid: true}, pgtype.Text{String: reason, Valid: true}
		c.RequestedAt = pgtype.Timestamptz{Time: now, Valid: true}
		return "write_off_requested", nil
	}, reason)
}

// ApproveWriteOff is the checker's step: another staff member than the
// maker, with a fresh step-up, writes the charge off.
func (s *Service) ApproveWriteOff(ctx context.Context, staffID, sessionID, chargeID uuid.UUID) (UncollectedCharge, error) {
	return s.decideCharge(ctx, staffID, sessionID, chargeID, func(c *store.LedgerUncollectedCharge, now time.Time) (string, error) {
		if err := awaitingDecision(*c, staffID); err != nil {
			return "", err
		}
		c.Status = ChargeWrittenOff
		c.DecidedBy, c.DecidedAt = pgtype.UUID{Bytes: staffID, Valid: true}, pgtype.Timestamptz{Time: now, Valid: true}
		return "written_off", nil
	}, "")
}

// RejectWriteOff is the checker's other step: the charge is open again,
// to be collected; the reason is in its audit trail.
func (s *Service) RejectWriteOff(ctx context.Context, staffID, sessionID, chargeID uuid.UUID, reason string) (UncollectedCharge, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return UncollectedCharge{}, fmt.Errorf("%w: a reason of 1 to 500 characters is required", ErrValidation)
	}
	return s.decideCharge(ctx, staffID, sessionID, chargeID, func(c *store.LedgerUncollectedCharge, _ time.Time) (string, error) {
		if err := awaitingDecision(*c, staffID); err != nil {
			return "", err
		}
		c.Status = ChargeOpen
		c.RequestedBy, c.RequestReason, c.RequestedAt = pgtype.UUID{}, pgtype.Text{}, pgtype.Timestamptz{}
		return "write_off_rejected", nil
	}, reason)
}

func awaitingDecision(c store.LedgerUncollectedCharge, staffID uuid.UUID) error {
	if c.Status != ChargeWriteOffRequested {
		return fmt.Errorf("%w: no write-off awaits a decision; the charge is %s", ErrChargeDecided, c.Status)
	}
	if c.RequestedBy.Valid && uuid.UUID(c.RequestedBy.Bytes) == staffID {
		return ErrMakerCannotApprove
	}
	return nil
}

// decideCharge runs a staff step on a charge in its client's
// transaction, under the charge's lock, with its audit row and event.
func (s *Service) decideCharge(ctx context.Context, staffID, sessionID, chargeID uuid.UUID,
	step func(c *store.LedgerUncollectedCharge, now time.Time) (string, error), reason string) (UncollectedCharge, error) {
	if err := s.requireStaffStepUp(ctx, staffID, sessionID); err != nil {
		return UncollectedCharge{}, err
	}
	var tenant uuid.UUID
	err := s.pool.WithRoleTx(ctx, uncollectedReviewRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenant, err = store.New(tx).GetUncollectedTenant(ctx, chargeID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return UncollectedCharge{}, fmt.Errorf("%w: no uncollected charge %s", ErrNotFound, chargeID)
	}
	if err != nil {
		return UncollectedCharge{}, err
	}
	var out UncollectedCharge
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		c, err := q.LockUncollectedCharge(ctx, chargeID)
		if err != nil {
			return err
		}
		from, now := c.Status, s.clk.Now()
		change, err := step(&c, now)
		if err != nil {
			return err
		}
		if err := updateCharge(ctx, q, c); err != nil {
			return err
		}
		acct, err := q.GetAccount(ctx, c.AccountID)
		if err != nil {
			return err
		}
		if err := s.chargeChanged(ctx, tx, c, acct, change, from, &staffID, reason); err != nil {
			return err
		}
		out = chargeView(c)
		changes, err := q.ListUncollectedChanges(ctx, c.ID)
		for _, ch := range changes {
			out.Changes = append(out.Changes, changeView(ch))
		}
		return err
	})
	return out, err
}

func updateCharge(ctx context.Context, q *store.Queries, c store.LedgerUncollectedCharge) error {
	return q.UpdateUncollectedCharge(ctx, store.UpdateUncollectedChargeParams{
		ID: c.ID, Status: c.Status, CollectedAt: c.CollectedAt, RequestedBy: c.RequestedBy, RequestReason: c.RequestReason,
		RequestedAt: c.RequestedAt, DecidedBy: c.DecidedBy, DecidedAt: c.DecidedAt,
	})
}

func addChange(ctx context.Context, q *store.Queries, c store.LedgerUncollectedCharge, change, from string, actor *uuid.UUID, reason string, at time.Time) error {
	id, err := ids.New()
	if err != nil {
		return err
	}
	return q.CreateUncollectedChange(ctx, store.CreateUncollectedChangeParams{
		ID: id, TenantID: c.TenantID, ChargeID: c.ID, Change: change, FromStatus: text(from), ToStatus: c.Status,
		Actor: pgUUID(actor), Reason: text(reason), At: at,
	})
}

// chargeChanged writes the charge's audit row and
// uncollected_charge.changed (internal) for the change.
func (s *Service) chargeChanged(ctx context.Context, tx pgx.Tx, c store.LedgerUncollectedCharge, acct store.LedgerAccount, change, from string, actor *uuid.UUID, reason string) error {
	now := s.clk.Now()
	if err := addChange(ctx, store.New(tx), c, change, from, actor, reason, now); err != nil {
		return err
	}
	id, err := ids.New()
	if err != nil {
		return err
	}
	data := map[string]any{
		"tenant_id": c.TenantID, "environment": environmentOf(acct.Currency), "charge_id": c.ID, "account_id": c.AccountID,
		"hold_id": c.HoldID, "service_code": acct.ServiceCode.String, "currency": acct.Currency,
		"tokens": toDecimal(c.Tokens).String(), "change": change, "status": c.Status,
	}
	if actor != nil {
		data["actor"] = *actor
	}
	if reason != "" {
		data["reason"] = reason
	}
	env, err := platformevents.New(id, "uncollected_charge.changed", 1, c.TenantID, now, "", data)
	if err != nil {
		return fmt.Errorf("app: building uncollected_charge.changed: %w", err)
	}
	return outbox.Write(ctx, tx, "uncollected_charge", c.ID, env)
}

func chargeView(r store.LedgerUncollectedCharge) UncollectedCharge {
	out := UncollectedCharge{
		ID: r.ID, TenantID: r.TenantID, AccountID: r.AccountID, HoldID: r.HoldID, Tokens: toDecimal(r.Tokens),
		Events: r.Events, Status: r.Status, CreatedAt: r.CreatedAt, RequestReason: r.RequestReason.String,
	}
	if r.CollectedAt.Valid {
		out.CollectedAt = &r.CollectedAt.Time
	}
	if r.RequestedBy.Valid {
		v := uuid.UUID(r.RequestedBy.Bytes)
		out.RequestedBy = &v
	}
	if r.DecidedBy.Valid {
		v := uuid.UUID(r.DecidedBy.Bytes)
		out.DecidedBy = &v
	}
	if r.DecidedAt.Valid {
		out.DecidedAt = &r.DecidedAt.Time
	}
	return out
}

func changeView(c store.LedgerUncollectedChargeChange) UncollectedChange {
	out := UncollectedChange{Change: c.Change, From: c.FromStatus.String, To: c.ToStatus, Reason: c.Reason.String, At: c.At}
	if c.Actor.Valid {
		v := uuid.UUID(c.Actor.Bytes)
		out.Actor = &v
	}
	return out
}

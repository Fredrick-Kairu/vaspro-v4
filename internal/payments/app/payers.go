package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/store"
)

// The payer allowlist (task 8.2c-2, OQ-38): the numbers a live API
// top-up may prompt, per account. Only the dashboard changes it
// (billing:manage and a fresh step-up); every change is
// payer_allowlist.changed, with no number. Dashboard top-ups aren't
// limited by it.

// MaxPayers is the most numbers an account's allowlist holds.
const MaxPayers = 20

var (
	// ErrPayerNotAllowed: a live API top-up to a number not on the
	// account's allowlist (VAL-4030).
	ErrPayerNotAllowed = errors.New("app: the payer isn't on the account's payer allowlist")
	// ErrAllowlistFull: the allowlist holds MaxPayers already (VAL-4031).
	ErrAllowlistFull = errors.New("app: the payer allowlist is full")
	// ErrOverAPIMaximum: a live API top-up over the pack's maximum
	// (PAY-6509).
	ErrOverAPIMaximum = errors.New("app: over the API top-up maximum")
)

// TooManyTopups is a live API top-up past the pack's rolling-hour limit
// (RATE-4290), and when one more may start.
type TooManyTopups struct{ RetryAfter time.Duration }

func (e *TooManyTopups) Error() string {
	return fmt.Sprintf("app: too many API top-ups; retry after %s", e.RetryAfter)
}

// Payer is one number on an account's allowlist.
type Payer struct {
	ID        uuid.UUID
	Phone     string
	CreatedBy uuid.UUID
	CreatedAt time.Time
}

// ListPayers is the account's allowlist, oldest first (billing:read).
func (s *Service) ListPayers(ctx context.Context, user, tenant uuid.UUID) ([]Payer, error) {
	if _, err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	var out []Payer
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListPayers(ctx, tenant)
		for _, r := range rows {
			out = append(out, payerOf(r))
		}
		return err
	})
	return out, err
}

// AddPayer puts a number on the account's allowlist: billing:manage, a
// fresh step-up, a mobile of the account's country, at most MaxPayers.
// A number already listed is returned as it is, with no event.
func (s *Service) AddPayer(ctx context.Context, user, session, tenant uuid.UUID, phone string) (Payer, bool, error) {
	info, err := s.requireTenant(ctx, user, tenant, PermBillingManage)
	if err != nil {
		return Payer{}, false, err
	}
	if err := s.requireStepUp(ctx, user, session); err != nil {
		return Payer{}, false, err
	}
	pack, ok := s.packs[info.CountryCode]
	if !ok {
		return Payer{}, false, fmt.Errorf("%w: no pack for %s", ErrTopupUnavailable, info.CountryCode)
	}
	if err := domain.ValidatePayer(phone, domain.TopupRules{CountryCode: pack.Numbering.CountryCode, NationalNumberLength: pack.Numbering.NationalSignificantNumberLength}); err != nil {
		return Payer{}, false, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	var (
		out     Payer
		created bool
	)
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockTenantPayers(ctx, tenant); err != nil {
			return err
		}
		if existing, err := q.GetPayerByPhone(ctx, store.GetPayerByPhoneParams{TenantID: tenant, PhoneE164: phone}); err == nil {
			out = payerOf(existing)
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		n, err := q.CountPayers(ctx, tenant)
		if err != nil {
			return err
		}
		if n >= MaxPayers {
			return ErrAllowlistFull
		}
		id, err := ids.New()
		if err != nil {
			return err
		}
		row, err := q.InsertPayer(ctx, store.InsertPayerParams{ID: id, TenantID: tenant, PhoneE164: phone, CreatedBy: user, CreatedAt: s.clk.Now()})
		if err != nil {
			return fmt.Errorf("app: adding the payer: %w", err)
		}
		out, created = payerOf(row), true
		return s.writeAllowlistEvent(ctx, tx, tenant, row.ID, "added", user, n+1)
	})
	return out, created, err
}

// RemovePayer takes a number off the account's allowlist: billing:manage
// and a fresh step-up.
func (s *Service) RemovePayer(ctx context.Context, user, session, tenant, id uuid.UUID) error {
	if _, err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return err
	}
	if err := s.requireStepUp(ctx, user, session); err != nil {
		return err
	}
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockTenantPayers(ctx, tenant); err != nil {
			return err
		}
		if _, err := q.DeletePayer(ctx, store.DeletePayerParams{TenantID: tenant, ID: id}); errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no payer %s", ErrNotFound, id)
		} else if err != nil {
			return err
		}
		n, err := q.CountPayers(ctx, tenant)
		if err != nil {
			return err
		}
		return s.writeAllowlistEvent(ctx, tx, tenant, id, "removed", user, n)
	})
}

func (s *Service) requireStepUp(ctx context.Context, user, session uuid.UUID) error {
	if s.identity == nil {
		return errors.New("app: no identity adapter for step-up")
	}
	fresh, err := s.identity.IsStepUpFresh(ctx, user, session)
	if err != nil {
		return fmt.Errorf("app: checking step-up: %w", err)
	}
	if !fresh {
		return ErrStepUpRequired
	}
	return nil
}

func (s *Service) writeAllowlistEvent(ctx context.Context, tx pgx.Tx, tenant, entry uuid.UUID, action string, user uuid.UUID, entries int64) error {
	eventID, err := ids.New()
	if err != nil {
		return err
	}
	now := s.clk.Now()
	env, err := platformevents.New(eventID, "payer_allowlist.changed", 1, tenant, now, "", map[string]any{
		"tenant_id": tenant, "environment": "live", "entry_id": entry, "action": action,
		"changed_by": user, "entries": entries, "changed_at": now,
	})
	if err != nil {
		return fmt.Errorf("app: building payer_allowlist.changed: %w", err)
	}
	return outbox.Write(ctx, tx, "payer_allowlist", entry, env)
}

func payerOf(r store.PaymentsPayerAllowlist) Payer {
	return Payer{ID: r.ID, Phone: r.PhoneE164, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt}
}

// liveClientGuardrails checks a live API client's top-up (OQ-38): the
// country takes them, the amount is within the pack's maximum, the payer
// is on the allowlist, and the account is under its rolling-hour limit.
// The returned token gives the count back if the top-up goes no further.
func (s *Service) liveClientGuardrails(ctx context.Context, tenant uuid.UUID, country, key string, amountMinor int64, phone *string) (string, error) {
	pack, ok := s.packs[country]
	if !ok || pack.APITopups == nil || s.limiter == nil {
		return "", ErrLiveClientTopups
	}
	if amountMinor > pack.APITopups.MaxAmountMinor {
		return "", fmt.Errorf("%w: at most %d", ErrOverAPIMaximum, pack.APITopups.MaxAmountMinor)
	}
	replay := false
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if phone != nil {
			allowed, err := q.PayerAllowed(ctx, store.PayerAllowedParams{TenantID: tenant, PhoneE164: *phone})
			if err != nil {
				return err
			}
			if !allowed {
				return ErrPayerNotAllowed
			}
		}
		if key == "" {
			return nil
		}
		_, err := q.GetPaymentIntentByIdempotencyKey(ctx, store.GetPaymentIntentByIdempotencyKeyParams{TenantID: tenant, IdempotencyKey: key})
		replay = err == nil
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil || replay { // a replayed key started its top-up already: counted then
		return "", err
	}
	token, retry, err := s.limiter.Take(ctx, tenant, pack.APITopups.PerHour, time.Hour, s.clk.Now())
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", &TooManyTopups{RetryAfter: retry}
	}
	return token, nil
}

// giveBack returns a guardrail's count when the top-up went no further.
func (s *Service) giveBack(ctx context.Context, tenant uuid.UUID, token string) {
	if token == "" || s.limiter == nil {
		return
	}
	if err := s.limiter.Give(ctx, tenant, token); err != nil {
		s.log.ErrorContext(ctx, "payments: giving back an API top-up's count", "tenant_id", tenant, "error", err)
	}
}

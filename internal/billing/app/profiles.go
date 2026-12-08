package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
)

// defaultPaymentTerms is §6's default when a pack has no billing block.
const defaultPaymentTerms = 7

// Profile is an account's billing profile.
type Profile struct {
	TenantID                                         uuid.UUID
	CountryCode, Currency, Timezone, Mode            string
	BillingDay, PaymentTermsDays                     int
	AutoPay                                          bool
	AutoPaySources                                   []string
	AutoPayCardID                                    *uuid.UUID
	BillingEmail, BillingName, TaxPin, PostalAddress string
}

func toProfile(p store.BillingBillingProfile) Profile {
	return Profile{TenantID: p.TenantID, CountryCode: p.CountryCode, Currency: p.Currency, Timezone: p.Timezone,
		Mode: p.Mode, BillingDay: int(p.BillingDay), PaymentTermsDays: int(p.PaymentTermsDays), AutoPay: p.AutoPay,
		AutoPaySources: p.AutoPaySources, BillingEmail: p.BillingEmail, BillingName: p.BillingName,
		TaxPin: p.TaxPin.String, PostalAddress: p.PostalAddress.String, AutoPayCardID: optUUID(p.AutoPayCardID)}
}

func optUUID(u pgtype.UUID) *uuid.UUID {
	if !u.Valid {
		return nil
	}
	id := uuid.UUID(u.Bytes)
	return &id
}

// tenantCreated is what billing reads of accounts' tenant.created.
type tenantCreated struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	DisplayName string    `json:"display_name"`
	CountryCode string    `json:"country_code"`
	CreatedBy   uuid.UUID `json:"created_by"`
}

// HandleTenantCreated makes a new account's billing profile (OQ-45):
// the country from the event, currency, time zone and payment terms from
// its pack, the display name as the billing name, billing day 1, and the
// account's billing email, else its creator's. Once per event and per
// account. A malformed event is dropped; any other failure is returned,
// writing nothing, so the bus retries and in the end dead-letters it.
func (s *Service) HandleTenantCreated(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil || env.Type != "tenant.created" {
		s.logger.WarnContext(ctx, "billing: dropping an event that isn't a readable tenant.created")
		return nil
	}
	var ev tenantCreated
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID == uuid.Nil || ev.CountryCode == "" || ev.DisplayName == "" {
		s.logger.WarnContext(ctx, "billing: dropping a tenant.created without its account", "event_id", env.ID)
		return nil
	}
	pack, ok := s.packs[ev.CountryCode]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoPack, ev.CountryCode)
	}
	tenant, err := s.accounts.DescribeTenant(ctx, ev.TenantID)
	if err != nil {
		return fmt.Errorf("app: describing account %s: %w", ev.TenantID, err)
	}
	email := tenant.BillingEmail
	if email == "" {
		if email, err = s.identity.UserEmail(ctx, ev.CreatedBy); err != nil {
			return fmt.Errorf("app: the creator's email for account %s: %w", ev.TenantID, err)
		}
	}
	terms := defaultPaymentTerms
	if pack.Billing != nil {
		terms = pack.Billing.PaymentTermsDays
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, env.ID)
		if err != nil || already {
			return err
		}
		_, err = store.New(tx).CreateBillingProfile(ctx, store.CreateBillingProfileParams{
			TenantID: ev.TenantID, Currency: pack.Currency.Code, CountryCode: ev.CountryCode, Timezone: pack.Timezone,
			BillingEmail: email, BillingName: ev.DisplayName, PaymentTermsDays: int16(terms), //nolint:gosec // G115: the pack bounds it to 90
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // the account already has one
		}
		return err
	})
}

// GetProfile is the account's billing profile (billing:read).
func (s *Service) GetProfile(ctx context.Context, user, tenant uuid.UUID) (Profile, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return Profile{}, err
	}
	var out Profile
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		p, err := store.New(tx).GetBillingProfile(ctx, tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, tenant)
		}
		out = toProfile(p)
		return err
	})
	return out, err
}

// UpdateProfile changes the fields given (billing:manage); the billing
// email and auto-pay also need a fresh step-up (OQ-49).
func (s *Service) UpdateProfile(ctx context.Context, user, session, tenant uuid.UUID, c domain.ProfileChange) (Profile, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return Profile{}, err
	}
	if err := domain.CheckProfileChange(c); err != nil {
		return Profile{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if c.NeedsStepUp() {
		if err := s.requireStepUp(ctx, user, session); err != nil {
			return Profile{}, err
		}
	}
	params := store.UpdateBillingProfileParams{TenantID: tenant, UpdatedAt: s.clock.Now()}
	if c.BillingDay != nil {
		params.BillingDay = pgtype.Int2{Int16: int16(*c.BillingDay), Valid: true} //nolint:gosec // G115: 1 to 28, checked
	}
	params.BillingEmail = optText(c.BillingEmail)
	params.BillingName = optText(c.BillingName)
	params.TaxPin = optText(c.TaxPin)
	params.PostalAddress = optText(c.PostalAddress)
	if c.AutoPay != nil {
		params.AutoPay = pgtype.Bool{Bool: *c.AutoPay, Valid: true}
	}
	params.AutoPaySources = c.AutoPaySources
	if c.AutoPayCardID != nil {
		params.AutoPayCardID = pgtype.UUID{Bytes: *c.AutoPayCardID, Valid: true}
	}
	var out Profile
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		p, err := store.New(tx).UpdateBillingProfile(ctx, params)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, tenant)
		}
		out = toProfile(p)
		return err
	})
	return out, err
}

func optText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

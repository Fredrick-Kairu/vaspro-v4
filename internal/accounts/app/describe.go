package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/store"
)

// TenantProfile is what another service needs about an account when no
// user is in hand (task 7.4, answered 24 Nov): messaging for every send,
// an API client's included.
type TenantProfile struct {
	CountryCode string
	Currency    string
	Timezone    string
	Status      string // active, suspended, archived
	Tier        domain.Tier
	// Services maps each service the account has selected to its status
	// (selected, enabled, suspended).
	Services map[string]string
	// TierCaps are VASPRO's caps for the account's country and tier
	// (OD-04), day before month.
	TierCaps []TierCap
	// BillingEmail is the account's, as given; "" when none was (task 9.2).
	BillingEmail string
}

// TierCap is one of VASPRO's caps on a tier (accounts.tier_caps).
type TierCap struct {
	Metric string // sms_messages …
	Period string // day or month
	Value  int64
}

// DescribeTenant answers for an account without checking a user: it
// trusts the tenant, as the ledger's gRPC API does, so only VASPRO's own
// services may reach it. An unknown account is ErrNotFound.
func (s *Service) DescribeTenant(ctx context.Context, tenantID uuid.UUID) (TenantProfile, error) {
	var p TenantProfile
	err := s.pool.WithTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.GetTenantByID(ctx, tenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		services, err := q.ListTenantServices(ctx, tenantID)
		if err != nil {
			return err
		}
		caps, err := q.ListTierCaps(ctx, store.ListTierCapsParams{CountryCode: row.CountryCode, Tier: row.Tier})
		if err != nil {
			return err
		}
		p = TenantProfile{
			CountryCode: row.CountryCode, Currency: row.DefaultCurrency, Timezone: row.Timezone,
			Status: row.Status, Tier: domain.Tier(row.Tier), Services: map[string]string{},
			BillingEmail: row.BillingEmail.String,
		}
		for _, ts := range services {
			p.Services[ts.ServiceCode] = ts.Status
		}
		for _, c := range caps {
			p.TierCaps = append(p.TierCaps, TierCap{Metric: c.Metric, Period: c.Period, Value: c.Value})
		}
		return nil
	})
	if err != nil {
		return TenantProfile{}, fmt.Errorf("app: describing %s: %w", tenantID, err)
	}
	return p, nil
}

// TenantAdmins answers the user IDs of the account's active Admins with
// no user (task 11.7, for billing's wallet alert emails). An unknown
// account is ErrNotFound.
func (s *Service) TenantAdmins(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.pool.WithTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.GetTenantByID(ctx, tenantID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		var err error
		out, err = q.ListActiveMembersWithRole(ctx, store.ListActiveMembersWithRoleParams{TenantID: tenantID, RoleID: domain.BuiltinAdminRoleID})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("app: listing %s's admins: %w", tenantID, err)
	}
	return out, nil
}

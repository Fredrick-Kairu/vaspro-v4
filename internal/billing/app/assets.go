package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
)

// staffSource is the source_type of an asset staff entered by hand (OQ-50).
const staffSource = "staff"

// Asset is one entry of the register.
type Asset struct {
	ID                                                          uuid.UUID
	Kind, Label, CountryCode, OperatorCode, RevenueCode, Status string
	SourceType, Currency, Interval                              string
	FeeMinor                                                    int64
	PricesIncludeTax                                            bool
	BillingStartsOn, NextBillOn                                 time.Time
	ReleasedOn                                                  *time.Time
}

// StaffAsset is an asset staff add by hand, for an account; it's billed
// in the account's currency.
type StaffAsset struct {
	TenantID uuid.UUID
	domain.Asset
}

func toAsset(a store.BillingBillableAsset) Asset {
	out := Asset{ID: a.ID, Kind: string(a.Kind), Label: a.Label, CountryCode: a.CountryCode, OperatorCode: a.OperatorCode.String,
		RevenueCode: a.RevenueCode, Status: a.Status, SourceType: a.SourceType, Currency: a.Currency, Interval: a.Interval,
		FeeMinor: a.FeeMinor, PricesIncludeTax: a.PricesIncludeTax, BillingStartsOn: a.BillingStartsOn.Time, NextBillOn: a.NextBillOn.Time}
	if a.ReleasedOn.Valid {
		out.ReleasedOn = &a.ReleasedOn.Time
	}
	return out
}

// assetActivated and assetReleased are what billing reads of the
// producers' events (docs/events/billable_asset.*).
type assetActivated struct {
	TenantID         uuid.UUID `json:"tenant_id"`
	AssetType        string    `json:"asset_type"`
	SourceID         uuid.UUID `json:"source_id"`
	Kind             string    `json:"kind"`
	Label            string    `json:"label"`
	CountryCode      string    `json:"country_code"`
	OperatorCode     *string   `json:"operator_code"`
	RevenueCode      string    `json:"revenue_code"`
	Currency         string    `json:"currency"`
	FeeMinor         int64     `json:"fee_minor"`
	PricesIncludeTax bool      `json:"prices_include_tax"`
	Interval         string    `json:"interval"`
	BillingStartsOn  string    `json:"billing_starts_on"`
}

type assetReleased struct {
	TenantID   uuid.UUID `json:"tenant_id"`
	AssetType  string    `json:"asset_type"`
	SourceID   uuid.UUID `json:"source_id"`
	ReleasedOn string    `json:"released_on"`
}

// HandleAssetEvent applies billable_asset.activated and .released from
// Applications and USSD to the register (OQ-50), once per event and per
// source. An event naming another account than its envelope is dropped;
// anything else refused (no profile yet, a fee in another currency, a
// release before its activation) is returned, writing nothing, so the
// bus retries it and in the end dead-letters it.
func (s *Service) HandleAssetEvent(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		s.logger.WarnContext(ctx, "billing: dropping an unreadable asset event")
		return nil
	}
	var head struct {
		TenantID uuid.UUID `json:"tenant_id"`
	}
	if err := json.Unmarshal(env.Data, &head); err != nil || head.TenantID == uuid.Nil || head.TenantID != env.TenantID {
		s.logger.WarnContext(ctx, "billing: dropping an asset event that doesn't name its account consistently", "event_id", env.ID)
		return nil
	}
	switch env.Type {
	case "billable_asset.activated":
		var ev assetActivated
		if err := json.Unmarshal(env.Data, &ev); err != nil {
			return fmt.Errorf("%w: %w", ErrValidation, err)
		}
		return s.applyActivation(ctx, env.ID, ev)
	case "billable_asset.released":
		var ev assetReleased
		if err := json.Unmarshal(env.Data, &ev); err != nil {
			return fmt.Errorf("%w: %w", ErrValidation, err)
		}
		return s.applyRelease(ctx, env.ID, ev)
	}
	return nil
}

func (s *Service) applyActivation(ctx context.Context, eventID uuid.UUID, ev assetActivated) error {
	starts, err := time.Parse(time.DateOnly, ev.BillingStartsOn)
	if err != nil {
		return fmt.Errorf("%w: billing_starts_on %q", ErrValidation, ev.BillingStartsOn)
	}
	a := domain.Asset{Kind: ev.Kind, Label: ev.Label, CountryCode: ev.CountryCode, RevenueCode: ev.RevenueCode, Currency: ev.Currency,
		FeeMinor: ev.FeeMinor, PricesIncludeTax: ev.PricesIncludeTax, Interval: ev.Interval, BillingStartsOn: starts}
	if ev.OperatorCode != nil {
		a.OperatorCode = *ev.OperatorCode
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, eventID)
		if err != nil || already {
			return err
		}
		_, err = s.activate(ctx, tx, ev.TenantID, ev.AssetType, ev.SourceID, a)
		return err
	})
}

// activate adds an asset to the register in the account's transaction,
// once per source, with asset.billing_started. It's billed from
// billing_starts_on in the account's currency.
func (s *Service) activate(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, sourceType string, sourceID uuid.UUID, a domain.Asset) (store.BillingBillableAsset, error) {
	q := store.New(tx)
	profile, err := q.GetBillingProfile(ctx, tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.BillingBillableAsset{}, fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, tenant)
	}
	if err != nil {
		return store.BillingBillableAsset{}, err
	}
	if a.Currency == "" { // entered by hand: the account's
		a.Currency = profile.Currency
	}
	if a.CountryCode == "" {
		a.CountryCode = profile.CountryCode
	}
	if err := domain.CheckAsset(a); err != nil {
		return store.BillingBillableAsset{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if a.Currency != profile.Currency {
		return store.BillingBillableAsset{}, fmt.Errorf("%w: the fee is in %s, the account in %s", ErrValidation, a.Currency, profile.Currency)
	}
	id, err := ids.New()
	if err != nil {
		return store.BillingBillableAsset{}, err
	}
	row, err := q.CreateBillableAsset(ctx, store.CreateBillableAssetParams{
		ID: id, TenantID: tenant, Kind: store.BillingAssetKind(a.Kind), Label: a.Label, CountryCode: a.CountryCode,
		OperatorCode: pgtype.Text{String: a.OperatorCode, Valid: a.OperatorCode != ""}, SourceType: sourceType, SourceID: sourceID,
		RevenueCode: a.RevenueCode, FeeMinor: a.FeeMinor, Currency: a.Currency, PricesIncludeTax: a.PricesIncludeTax,
		Interval: a.Interval, BillingStartsOn: pgDate(a.BillingStartsOn),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return q.GetAssetBySource(ctx, store.GetAssetBySourceParams{SourceType: sourceType, SourceID: sourceID})
	}
	if err != nil {
		return store.BillingBillableAsset{}, err
	}
	return row, s.assetEvent(ctx, tx, "asset.billing_started", row, map[string]any{
		"currency": row.Currency, "fee_minor": row.FeeMinor, "interval": row.Interval,
		"billing_starts_on": row.BillingStartsOn.Time.Format(time.DateOnly),
	})
}

func (s *Service) applyRelease(ctx context.Context, eventID uuid.UUID, ev assetReleased) error {
	on, err := time.Parse(time.DateOnly, ev.ReleasedOn)
	if err != nil {
		return fmt.Errorf("%w: released_on %q", ErrValidation, ev.ReleasedOn)
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, eventID)
		if err != nil || already {
			return err
		}
		a, err := store.New(tx).GetAssetBySource(ctx, store.GetAssetBySourceParams{SourceType: ev.AssetType, SourceID: ev.SourceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no asset for %s %s yet", ErrNotFound, ev.AssetType, ev.SourceID)
		}
		if err != nil {
			return err
		}
		_, err = s.release(ctx, tx, a.ID, on)
		return err
	})
}

// release ends an asset's billing at releasedOn, with asset.released; an
// asset already released is left as it is.
func (s *Service) release(ctx context.Context, tx pgx.Tx, id uuid.UUID, on time.Time) (store.BillingBillableAsset, error) {
	q := store.New(tx)
	a, err := q.GetAssetForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, fmt.Errorf("%w: asset %s", ErrNotFound, id)
	}
	if err != nil || a.Status == "released" {
		return a, err
	}
	if err := domain.CheckRelease(a.BillingStartsOn.Time, on); err != nil {
		return a, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	row, err := q.ReleaseAsset(ctx, store.ReleaseAssetParams{ID: id, ReleasedOn: pgDate(on)})
	if err != nil {
		return a, err
	}
	return row, s.assetEvent(ctx, tx, "asset.released", row, map[string]any{"released_on": on.Format(time.DateOnly)})
}

// assetEvent writes one of the register's client events.
func (s *Service) assetEvent(ctx context.Context, tx pgx.Tx, eventType string, a store.BillingBillableAsset, extra map[string]any) error {
	data := map[string]any{"tenant_id": a.TenantID, "environment": "live", "asset_id": a.ID, "kind": a.Kind, "label": a.Label,
		"source_type": a.SourceType, "source_id": a.SourceID} // task 10.5: the producer finds its record
	for k, v := range extra {
		data[k] = v
	}
	id, err := ids.New()
	if err != nil {
		return err
	}
	env, err := events.New(id, eventType, 1, a.TenantID, s.clock.Now().UTC(), "", data)
	if err != nil {
		return err
	}
	return outbox.Write(ctx, tx, "billable_asset", a.ID, env)
}

// CreateStaffAsset adds an asset by hand (staff, fresh step-up; OQ-50),
// recorded as source staff and named in an audit line.
func (s *Service) CreateStaffAsset(ctx context.Context, staff, session uuid.UUID, in StaffAsset) (Asset, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Asset{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return Asset{}, err
	}
	source, err := ids.New()
	if err != nil {
		return Asset{}, err
	}
	var out Asset
	err = s.pool.WithTenantTx(ctx, in.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		row, err := s.activate(ctx, tx, in.TenantID, staffSource, source, in.Asset)
		out = toAsset(row)
		return err
	})
	if err != nil {
		return Asset{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff added an asset", "staff_id", staff, "asset_id", out.ID, "tenant_id", in.TenantID,
		"kind", out.Kind, "fee_minor", out.FeeMinor, "currency", out.Currency)
	return out, nil
}

// ReleaseStaffAsset releases any asset by hand (staff, fresh step-up).
func (s *Service) ReleaseStaffAsset(ctx context.Context, staff, session, id uuid.UUID, on time.Time) (Asset, error) {
	if err := s.requireStaff(ctx, staff); err != nil {
		return Asset{}, err
	}
	if err := s.requireStepUp(ctx, staff, session); err != nil {
		return Asset{}, err
	}
	var tenant uuid.UUID
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		tenant, err = store.New(tx).FindAssetTenant(ctx, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, fmt.Errorf("%w: asset %s", ErrNotFound, id)
	}
	if err != nil {
		return Asset{}, err
	}
	var out Asset
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		row, err := s.release(ctx, tx, id, on)
		out = toAsset(row)
		return err
	})
	if err != nil {
		return Asset{}, err
	}
	s.logger.InfoContext(ctx, "billing: staff released an asset", "staff_id", staff, "asset_id", id, "tenant_id", tenant,
		"released_on", out.ReleasedOn)
	return out, nil
}

// ListAssets is the account's register, newest first (billing:read).
func (s *Service) ListAssets(ctx context.Context, user, tenant uuid.UUID) ([]Asset, error) {
	if err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	var out []Asset
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListAssets(ctx)
		for _, r := range rows {
			out = append(out, toAsset(r))
		}
		return err
	})
	return out, err
}

// AssetStanding is whether another service's asset is in the register
// and how many issued invoices for it still owe (task 11.6): USSD asks
// before a channel released for non-payment goes back to its owner. An
// asset not in the account's register is found false.
func (s *Service) AssetStanding(ctx context.Context, tenant uuid.UUID, sourceType string, sourceID uuid.UUID) (found bool, unpaid int, err error) {
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		a, err := q.GetAssetBySource(ctx, store.GetAssetBySourceParams{SourceType: sourceType, SourceID: sourceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := q.AssetUnpaidInvoices(ctx, pgtype.UUID{Bytes: a.ID, Valid: true})
		found, unpaid = true, int(n)
		return err
	})
	if err != nil {
		return false, 0, fmt.Errorf("billing: an asset's standing: %w", err)
	}
	return found, unpaid, nil
}

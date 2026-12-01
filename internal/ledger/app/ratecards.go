package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// ErrNoRate is a service with no rate card in force for the client, so
// its events can't be charged (BAL-4008).
var ErrNoRate = errors.New("app: no rate card for this service")

// RateQuery asks which rate card is in force (task 7.6). Operator and
// Variant are empty when the caller has none.
type RateQuery struct {
	Tenant   uuid.UUID
	Service  string
	Country  string
	Operator string
	Variant  string
	At       time.Time
}

// Rate is a rate card's answer.
type Rate struct {
	CardID           uuid.UUID
	TokensPerEvent   decimal.Decimal
	PricesIncludeTax bool
}

var (
	serviceCode = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	countryCode = regexp.MustCompile(`^[A-Z]{2}$`)
	variants    = []string{"", "transactional", "promotional", "international"}
)

// SyncRateCards writes the packs' standard rate cards into
// ledger.rate_cards as ledger_system (task 7.6, answered 24 Nov), as
// SyncTaxRates does for VAT. A card already there is left; one whose
// tokens or tax treatment differ for the same date stops startup: a new
// rate needs a new date. Whether prices include VAT is the pack's.
func (s *Service) SyncRateCards(ctx context.Context) error {
	return s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		for country, p := range s.packs {
			for _, c := range p.RateCards {
				tokens, err := decimal.NewFromString(c.TokensPerEvent)
				if err != nil {
					return fmt.Errorf("app: %s's %s rate card: %w", country, c.Service, err)
				}
				id, err := ids.New()
				if err != nil {
					return err
				}
				op, va := optionalText(c.Operator), optionalText(c.Variant)
				if err := q.CreateStandardRateCardIfNew(ctx, store.CreateStandardRateCardIfNewParams{
					ID: id, ServiceCode: c.Service, CountryCode: country, OperatorCode: op, Variant: va,
					TokensPerEvent: toNumeric(tokens), PricesIncludeTax: p.Tax.VATInclusiveByDefault, EffectiveFrom: c.EffectiveFrom,
				}); err != nil {
					return fmt.Errorf("app: syncing %s's %s rate card: %w", country, c.Service, err)
				}
				stored, err := q.GetStandardRateCard(ctx, store.GetStandardRateCardParams{
					ServiceCode: c.Service, CountryCode: country, OperatorCode: op, Variant: va, EffectiveFrom: c.EffectiveFrom,
				})
				if err != nil {
					return err
				}
				if !toDecimal(stored.TokensPerEvent).Equal(tokens) || stored.PricesIncludeTax != p.Tax.VATInclusiveByDefault {
					return fmt.Errorf("app: %s's %s rate card (%q, %q) from %s is %s tokens, the pack says %s: a new rate needs a new date",
						country, c.Service, c.Operator, c.Variant, c.EffectiveFrom.Format(time.DateOnly), toDecimal(stored.TokensPerEvent), tokens)
				}
			}
		}
		return nil
	})
}

// RateFor is the rate card in force for a client at a time (task 7.6):
// the client's own exception before the standard, a named operator and
// variant before any, the latest start. It reads in the client's
// transaction, so another client's exception is never seen.
func (s *Service) RateFor(ctx context.Context, rq RateQuery) (Rate, error) {
	switch {
	case rq.Tenant == uuid.Nil:
		return Rate{}, fmt.Errorf("%w: no tenant", ErrValidation)
	case !serviceCode.MatchString(rq.Service):
		return Rate{}, fmt.Errorf("%w: service %q", ErrValidation, rq.Service)
	case !countryCode.MatchString(rq.Country):
		return Rate{}, fmt.Errorf("%w: country %q", ErrValidation, rq.Country)
	case !slices.Contains(variants, rq.Variant):
		return Rate{}, fmt.Errorf("%w: variant %q", ErrValidation, rq.Variant)
	case rq.At.IsZero():
		return Rate{}, fmt.Errorf("%w: no time", ErrValidation)
	}
	var out Rate
	err := s.pool.WithTenantTx(ctx, rq.Tenant, func(ctx context.Context, tx pgx.Tx) error {
		card, err := store.New(tx).FindRateCard(ctx, store.FindRateCardParams{
			ServiceCode: rq.Service, CountryCode: rq.Country, EffectiveFrom: rq.At,
			OperatorCode: optionalText(rq.Operator), Variant: optionalText(rq.Variant),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoRate
		}
		if err != nil {
			return err
		}
		out = Rate{CardID: card.ID, TokensPerEvent: toDecimal(card.TokensPerEvent), PricesIncludeTax: card.PricesIncludeTax}
		return nil
	})
	return out, err
}

func optionalText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

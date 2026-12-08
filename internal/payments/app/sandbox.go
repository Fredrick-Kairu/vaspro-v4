package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
)

// The payments sandbox (task 8.2c, data model §12, OQ-37): an API
// client's top-ups and checkout links, in its own account only. A
// sandbox client's go to the STK simulator, in sandbox money (XTS), and
// prompt only the country's reserved numbers; live API top-ups wait for
// their guardrails (8.2c-2, payers.go): a payer allowlist, a rate limit
// and a per-request maximum.

const (
	// SandboxRail is the simulator's built-in rail (migration
	// 20261201110000).
	SandboxRail = "sandbox"
	// SandboxCurrency is the ledger's sandbox money.
	SandboxCurrency = "XTS"
	// SandboxRailAccountID is VASPRO's sandbox paybill.
	SandboxRailAccountID = "01900000-0000-7000-8000-000000000001"
)

var (
	// ErrNotReserved: a sandbox top-up's payer isn't one of the reserved
	// test numbers (VAL-4029).
	ErrNotReserved = errors.New("app: not a reserved test number")
	// ErrLiveClientTopups: a live API client's top-up or link where the
	// country takes none (no api_topups in its pack) (AUTH-4016).
	ErrLiveClientTopups = errors.New("app: live API top-ups aren't open yet")
)

// Client is an API client calling payments: its ID, its own account and
// its environment, as the gateway forwards them.
type Client struct {
	ID          uuid.UUID
	Tenant      uuid.UUID
	Environment environment.Environment
}

// clientAccount checks an API client works in tenant, and returns the
// account's country and currency. Another account's client finds nothing
// (ErrNotFound).
func (s *Service) clientAccount(ctx context.Context, c Client, tenant uuid.UUID) (adapters.TenantInfo, error) {
	if c.ID == uuid.Nil || c.Tenant != tenant {
		return adapters.TenantInfo{}, fmt.Errorf("%w: no account %s", ErrNotFound, tenant)
	}
	if s.accounts == nil {
		return adapters.TenantInfo{}, errors.New("app: no accounts adapter")
	}
	info, err := s.accounts.DescribeTenant(ctx, tenant)
	if errors.Is(err, adapters.ErrNoTenantAccess) {
		return adapters.TenantInfo{}, fmt.Errorf("%w: no account %s", ErrNotFound, tenant)
	}
	if err != nil {
		return adapters.TenantInfo{}, fmt.Errorf("app: describing the account: %w", err)
	}
	return info, nil
}

// StartClientTopup is an API client's top-up (scope payments:topup).
func (s *Service) StartClientTopup(ctx context.Context, c Client, tenant uuid.UUID, idempotencyKey string, amountMinor int64, phone string) (Topup, error) {
	info, err := s.clientAccount(ctx, c, tenant)
	if err != nil {
		return Topup{}, err
	}
	var token string
	if c.Environment == environment.Live {
		if token, err = s.liveClientGuardrails(ctx, tenant, info.CountryCode, idempotencyKey, amountMinor, &phone); err != nil {
			return Topup{}, err
		}
	}
	top, err := s.startTopup(ctx, tenant, info.CountryCode, info.Currency, c.Environment, idempotencyKey, amountMinor, phone, nil, nil)
	if err != nil { // refused before a push: it doesn't count
		s.giveBack(ctx, tenant, token)
	}
	return top, err
}

// GetClientTopup is one of the client's account's top-ups in its own
// environment.
func (s *Service) GetClientTopup(ctx context.Context, c Client, tenant, topupID uuid.UUID) (Topup, error) {
	if _, err := s.clientAccount(ctx, c, tenant); err != nil {
		return Topup{}, err
	}
	t, err := s.loadTopup(ctx, tenant, topupID)
	if err == nil && (t.Currency == SandboxCurrency) != (c.Environment == environment.Sandbox) {
		return Topup{}, fmt.Errorf("%w: no top-up %s", ErrNotFound, topupID)
	}
	return t, err
}

// CreateClientCheckoutLink is an API client's checkout link (scope
// payments:checkout), in its environment.
func (s *Service) CreateClientCheckoutLink(ctx context.Context, c Client, tenant uuid.UUID, amountMinor int64, ttl time.Duration) (CheckoutLink, error) {
	info, err := s.clientAccount(ctx, c, tenant)
	if err != nil {
		return CheckoutLink{}, err
	}
	// A live link is held to the maximum and counted with the account's
	// API top-ups; its payer is whoever pays it, so the allowlist doesn't
	// apply.
	var token string
	if c.Environment == environment.Live {
		if token, err = s.liveClientGuardrails(ctx, tenant, info.CountryCode, "", amountMinor, nil); err != nil {
			return CheckoutLink{}, err
		}
	}
	link, err := s.createCheckoutLink(ctx, tenant, info, c.Environment, amountMinor, ttl)
	if err != nil {
		s.giveBack(ctx, tenant, token)
	}
	return link, err
}

// ReceiveSandboxSTKCallback is the STK simulator's callback, recorded and
// applied as a real one is: in-process, so no source or path token, and
// for the sandbox paybill only.
func (s *Service) ReceiveSandboxSTKCallback(ctx context.Context, railAccountID uuid.UUID, body []byte) error {
	if railAccountID.String() != SandboxRailAccountID {
		return fmt.Errorf("%w: the simulator calls back for the sandbox paybill only", ErrBadCallback)
	}
	return s.intakeSTKCallback(ctx, railAccountID, body)
}

// topupRail is the rail a top-up in env goes on: the country's top-up
// rail live, the simulator's in sandbox (for a country with a sandbox).
func (s *Service) topupRail(pack *packs.Pack, env environment.Environment) (string, error) {
	if env == environment.Sandbox {
		if s.sandboxes[pack.CountryCode] == nil {
			return "", fmt.Errorf("%w: %s has no sandbox", ErrTopupUnavailable, pack.CountryCode)
		}
		return SandboxRail, nil
	}
	rail, ok := pack.TopupRail()
	if !ok {
		return "", fmt.Errorf("%w: %s has no top-up rail", ErrTopupUnavailable, pack.CountryCode)
	}
	return rail.Code, nil
}

// accountPack is the pack of the account's country.
func (s *Service) accountPack(ctx context.Context, tenant uuid.UUID) (*packs.Pack, error) {
	if s.accounts == nil {
		return nil, errors.New("app: no accounts adapter")
	}
	info, err := s.accounts.DescribeTenant(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("%w: the link's account: %w", ErrNotFound, err)
	}
	p, ok := s.packs[info.CountryCode]
	if !ok {
		return nil, fmt.Errorf("%w: no pack for %s", ErrTopupUnavailable, info.CountryCode)
	}
	return p, nil
}

// sandboxPack is the pack the simulator rail answers in: the country with
// a sandbox file (KE's today, as messaging's simulator; the first by
// code if there were several).
func (s *Service) sandboxPack() (*packs.Pack, error) {
	codes := slices.Sorted(maps.Keys(s.sandboxes))
	for _, cc := range codes {
		if p, ok := s.packs[cc]; ok {
			return p, nil
		}
	}
	return nil, fmt.Errorf("app: no pack for the sandbox rail")
}

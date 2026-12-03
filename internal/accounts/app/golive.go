package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/accounts/domain"
)

// GoLiveChecklist is the account's go-live checklist (account:read; task
// 8.5, OQ-42), worked out now.
func (s *Service) GoLiveChecklist(ctx context.Context, userID, tenantID uuid.UUID) (domain.GoLiveChecklist, error) {
	tenant, _, err := s.authorize(ctx, userID, tenantID, domain.PermAccountRead)
	if err != nil {
		return domain.GoLiveChecklist{}, err
	}
	return s.workOutGoLive(ctx, tenantID, domain.Tier(tenant.Tier))
}

// CheckGoLive is the checklist with no user, for identity before it
// creates a live API client. An unknown account is ErrNotFound.
func (s *Service) CheckGoLive(ctx context.Context, tenantID uuid.UUID) (domain.GoLiveChecklist, error) {
	p, err := s.DescribeTenant(ctx, tenantID)
	if err != nil {
		return domain.GoLiveChecklist{}, err
	}
	return s.workOutGoLive(ctx, tenantID, p.Tier)
}

// workOutGoLive asks the ledger and webhooks at once. Either failing fails the
// checklist: it never says done on a guess.
func (s *Service) workOutGoLive(ctx context.Context, tenantID uuid.UUID, tier domain.Tier) (domain.GoLiveChecklist, error) {
	if s.goLive == nil {
		return domain.GoLiveChecklist{}, errors.New("app: the go-live checklist isn't configured")
	}
	f := domain.GoLiveFacts{Tier: tier}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { f.LiveTopup, err = s.goLive.HasLiveTopup(gctx, tenantID); return err })
	g.Go(func() (err error) { f.LiveEndpoint, err = s.goLive.HasVerifiedLiveEndpoint(gctx, tenantID); return err })
	if err := g.Wait(); err != nil {
		return domain.GoLiveChecklist{}, fmt.Errorf("app: working out the go-live checklist: %w", err)
	}
	return domain.GoLive(f), nil
}

package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/store"
)

// HasLiveTopup answers the go-live checklist's "first top-up" (task 8.5,
// OQ-42): a top-up credited to the tenant's live main wallet from a real
// rail, or out of suspense. A staff dev top-up counts only where dev
// top-ups are on, so the dev server can be taken live.
func (s *Service) HasLiveTopup(ctx context.Context, tenant uuid.UUID) (bool, error) {
	var has bool
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		has, err = store.New(tx).HasLiveTopup(ctx, store.HasLiveTopupParams{TenantID: tenant, DevTopupsCount: s.devTopUps})
		return err
	})
	if err != nil {
		return false, fmt.Errorf("app: looking for a live top-up: %w", err)
	}
	return has, nil
}

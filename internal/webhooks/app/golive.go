package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/webhooks/store"
)

// HasVerifiedEndpoint answers the go-live checklist's callback URL (task
// 8.5, OQ-42): an active endpoint of the environment that has passed its
// challenge. It trusts the tenant, as the gRPC API does.
func (s *Service) HasVerifiedEndpoint(ctx context.Context, tenant uuid.UUID, environment string) (bool, error) {
	if environment != domain.EnvLive && environment != domain.EnvSandbox {
		return false, fmt.Errorf("%w: environment must be live or sandbox", ErrValidation)
	}
	var has bool
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		has, err = store.New(tx).HasActiveEndpoint(ctx, environment)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("app: looking for a verified endpoint: %w", err)
	}
	return has, nil
}

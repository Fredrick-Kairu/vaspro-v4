package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
)

// requireTenant asks accounts, on every call, whether the user may work
// in the account with the permission; no access reads as not found.
// Accounts or identity unreachable fails closed.
func (s *Service) requireTenant(ctx context.Context, user, tenant uuid.UUID, perm string) error {
	if s.accounts == nil {
		return errors.New("app: no accounts adapter for access checks")
	}
	err := s.accounts.CheckTenantAccess(ctx, user, tenant, perm)
	switch {
	case errors.Is(err, adapters.ErrNoTenantAccess):
		return fmt.Errorf("%w: no account %s", ErrNotFound, tenant)
	case errors.Is(err, adapters.ErrPermissionDenied):
		return fmt.Errorf("%w: %s", ErrPermissionDenied, perm)
	case err != nil:
		return fmt.Errorf("app: checking account access: %w", err)
	}
	return nil
}

// requireStepUp needs a fresh step-up on the caller's own session.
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

// requireStaff asks identity on every call, so a revocation takes effect
// at once (2.9).
func (s *Service) requireStaff(ctx context.Context, user uuid.UUID) error {
	if s.identity == nil {
		return errors.New("app: no identity adapter for staff checks")
	}
	staff, err := s.identity.IsStaff(ctx, user)
	if err != nil {
		return fmt.Errorf("app: checking staff: %w", err)
	}
	if !staff {
		return ErrNotStaff
	}
	return nil
}

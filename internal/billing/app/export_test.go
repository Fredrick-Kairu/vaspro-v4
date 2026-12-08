package app

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// SetBeforeClient runs f before each client a billing run bills, so a
// test can fail one, pause the run, or cut it short (nil removes it).
func SetBeforeClient(s *Service, f func(ctx context.Context, tenant uuid.UUID) error) {
	s.beforeClient = f
}

// SetAfterNumber runs f once an invoice has taken its number, inside the
// client's transaction, so a test can fail it there (nil removes it).
func SetAfterNumber(s *Service, f func(tenant uuid.UUID, number string) error) { s.afterNumber = f }

// BillClient bills one client's cycle as the run does.
func BillClient(ctx context.Context, s *Service, tenant uuid.UUID, at time.Time) (int, error) {
	return s.billClient(ctx, tenant, at)
}

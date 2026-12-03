package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/identity/store"
)

// The explorer (task 8.3, OQ-40): the portal runs calls with the user's
// sandbox key without ever holding its secret. A signed-in user mints a
// token for one of the selected account's sandbox clients; it's that
// client's token, with three more claims the gateway checks on every
// call: sid (the session, which must still be signed in), uid (the user,
// whose session it is) and via ("explorer").

// ExplorerTokenTTL is how long an explorer token lasts; there's no
// refresh, the explorer mints another.
const ExplorerTokenTTL = time.Hour

// ErrNotSandbox: the explorer mints tokens for sandbox clients only
// (AUTH-4016).
var ErrNotSandbox = errors.New("app: explorer tokens are for sandbox clients only")

// ExplorerToken mints a token for clientID, a sandbox client of tenant,
// for userID's session. requestedScope narrows the client's scopes; empty
// means all of them. A client that isn't the account's, revoked or
// expired is ErrNotFound.
func (s *Service) ExplorerToken(ctx context.Context, userID, sessionID, tenantID, clientID uuid.UUID, requestedScope string) (*Token, error) {
	var client store.IdentityApiClient
	err := s.pool.WithTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		client, err = store.New(tx).GetApiClientByID(ctx, store.GetApiClientByIDParams{ID: clientID, TenantID: tenantID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("app: looking up the api client: %w", err)
	}
	if client.RevokedAt.Valid || (client.ExpiresAt.Valid && !client.ExpiresAt.Time.After(s.clk.Now())) {
		return nil, ErrNotFound
	}
	if client.Environment != "sandbox" {
		return nil, ErrNotSandbox
	}
	granted, err := domain.GrantedScopes(client.Scopes, requestedScope)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return s.signClientToken(ctx, client, granted, ExplorerTokenTTL, map[string]string{
		"sid": sessionID.String(), "uid": userID.String(), "via": "explorer",
	})
}

// ExplorerSessionValid reports whether an explorer token's session still
// holds: userID's own session, still signed in, with credentials:read in
// tenantID. The gateway asks on every explorer call, so signing out or
// losing access ends the token at once.
func (s *Service) ExplorerSessionValid(ctx context.Context, userID, sessionID, tenantID uuid.UUID) (bool, error) {
	row, err := store.New(s.pool).GetActiveSessionByID(ctx, store.GetActiveSessionByIDParams{ID: sessionID, Now: s.clk.Now()})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("app: loading the session: %w", err)
	}
	if row.UserID != userID {
		return false, nil
	}
	err = s.checkTenantAccess(ctx, userID, tenantID, "credentials:read")
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, adapters.ErrNoTenantAccess), errors.Is(err, adapters.ErrPermissionDenied):
		return false, nil
	}
	return false, err
}

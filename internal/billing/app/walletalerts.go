package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/inbox"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/store"
)

// walletAlert is wallet.low_balance's and wallet.empty's data
// (docs/events).
type walletAlert struct {
	TenantID        uuid.UUID `json:"tenant_id"`
	Environment     string    `json:"environment"`
	ServiceCode     string    `json:"service_code"`
	Currency        string    `json:"currency"`
	TokensAvailable string    `json:"tokens_available"`
	LevelTokens     string    `json:"level_tokens"`
}

// walletAlertKinds are the ledger's events billing emails, by the kind
// the email says.
var walletAlertKinds = map[string]string{"wallet.low_balance": "low_balance", "wallet.empty": "empty"}

// HandleWalletAlert emails a live service wallet's alert (task 11.7) to
// the billing address and the account's active Admins, deduplicated,
// with a top-up link, once per event through the inbox. Sandbox wallets
// aren't emailed. The email is sent inside the transaction: a failure
// rolls back and the event is redelivered (a commit failing after the
// email could send it twice, rare). A malformed event is dropped; no
// billing profile yet is retried.
func (s *Service) HandleWalletAlert(ctx context.Context, raw []byte) error {
	var env events.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		s.logger.WarnContext(ctx, "billing: dropping an unreadable wallet alert")
		return nil
	}
	kind, known := walletAlertKinds[env.Type]
	var ev walletAlert
	if err := json.Unmarshal(env.Data, &ev); err != nil || !known || ev.TenantID == uuid.Nil || ev.TenantID != env.TenantID || ev.ServiceCode == "" {
		s.logger.WarnContext(ctx, "billing: dropping a wallet alert that doesn't name its account and wallet", "event_id", env.ID)
		return nil
	}
	return s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		already, err := inbox.MarkProcessed(ctx, tx, env.ID)
		if err != nil || already || ev.Environment != "live" {
			return err
		}
		profile, err := store.New(tx).GetBillingProfile(ctx, ev.TenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: account %s has no billing profile yet", ErrNotFound, ev.TenantID)
		}
		if err != nil {
			return err
		}
		to, err := s.alertRecipients(ctx, ev.TenantID, profile.BillingEmail)
		if err != nil {
			return err
		}
		return s.mailer.SendWalletAlert(ctx, adapters.WalletAlert{
			To: to, BillingName: profile.BillingName, Kind: kind, ServiceCode: ev.ServiceCode, Currency: ev.Currency,
			TokensAvailable: ev.TokensAvailable, Level: ev.LevelTokens,
			TopUpURL: s.dashboardURL + "/billing/top-up?service=" + url.QueryEscape(ev.ServiceCode),
		})
	})
}

// alertRecipients are the billing address and each active Admin's email,
// deduplicated without regard to case; an Admin with no email is left
// out.
func (s *Service) alertRecipients(ctx context.Context, tenant uuid.UUID, billing string) ([]string, error) {
	admins, err := s.accounts.TenantAdmins(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("app: the account's admins: %w", err)
	}
	to := []string{billing}
	for _, a := range admins {
		email, err := s.identity.UserEmail(ctx, a)
		if errors.Is(err, adapters.ErrNoUser) || email == "" {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("app: an admin's email: %w", err)
		}
		if !slices.ContainsFunc(to, func(e string) bool { return strings.EqualFold(e, email) }) {
			to = append(to, email)
		}
	}
	return to, nil
}

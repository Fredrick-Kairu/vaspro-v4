package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/store"
)

// darajaCredentialKinds are the credentials a Daraja paybill needs:
// the consumer key and secret, and the STK passkey.
var darajaCredentialKinds = []string{"app_key", "app_secret", "passkey"}

// cardCredentialKinds are each card provider's merchant credentials
// (task 9.7b-2): what staff set, and what the account needs before it
// can be verified. Pesapal's ipn_id is stored by
// RegisterCardNotifications, never typed in.
var cardCredentialKinds = map[string]struct{ set, required []string }{
	"paystack": {set: []string{"secret_key"}, required: []string{"secret_key"}},
	"pesapal":  {set: []string{"consumer_key", "consumer_secret"}, required: []string{"consumer_key", "consumer_secret", "ipn_id"}},
	"dpo":      {set: []string{"company_token", "service_type"}, required: []string{"company_token", "service_type"}},
}

// cardProviderOfRail is the card provider a rail belongs to, from the
// packs' card rules (card_paystack is Paystack's in KE).
func (s *Service) cardProviderOfRail(rail string) (string, bool) {
	for _, pk := range s.packs {
		if pk.Cards == nil {
			continue
		}
		for _, p := range pk.Cards.Providers {
			if p.Rail == rail {
				return p.Code, true
			}
		}
	}
	return "", false
}

// credentialKinds are what staff may set on a rail's account and what
// it needs to be verified.
func (s *Service) credentialKinds(rail string) (set, required []string) {
	if code, ok := s.cardProviderOfRail(rail); ok {
		k := cardCredentialKinds[code]
		return k.set, k.required
	}
	return darajaCredentialKinds, darajaCredentialKinds
}

// RailAccount is a rail account as the ops CLI sees it.
type RailAccount struct {
	ID          uuid.UUID
	RailCode    string
	AccountType string
	Number      string
	DisplayName string
	Status      string
}

// AddRailAccountRequest adds one of VASPRO's own top-up paybills.
type AddRailAccountRequest struct {
	StaffEmail  string
	RailCode    string
	Number      string
	DisplayName string
}

// SetRailCredentialRequest stores one credential of a rail account.
type SetRailCredentialRequest struct {
	StaffEmail    string
	RailAccountID uuid.UUID
	Kind          string
	Secret        []byte
}

// requireStaff finds the staff member with email (task 4.3, OQ-22):
// anyone else is ErrNotStaff; identity being down fails closed.
func (s *Service) requireStaff(ctx context.Context, email string) (uuid.UUID, error) {
	if s.identity == nil {
		return uuid.Nil, errors.New("app: no identity adapter for staff checks")
	}
	id, err := s.identity.StaffByEmail(ctx, email)
	if errors.Is(err, adapters.ErrNotStaff) {
		return uuid.Nil, ErrNotStaff
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("app: checking staff: %w", err)
	}
	return id, nil
}

// AddRailAccount adds a VASPRO top-up paybill (ops CLI, task 4.3),
// pending until its credentials are set and verified.
func (s *Service) AddRailAccount(ctx context.Context, req AddRailAccountRequest) (RailAccount, error) {
	staff, err := s.requireStaff(ctx, req.StaffEmail)
	if err != nil {
		return RailAccount{}, err
	}
	number, name := strings.TrimSpace(req.Number), strings.TrimSpace(req.DisplayName)
	if number == "" || name == "" {
		return RailAccount{}, fmt.Errorf("%w: a number and a display name are required", ErrValidation)
	}
	id, err := ids.New()
	if err != nil {
		return RailAccount{}, err
	}
	var out RailAccount
	err = s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		rail, err := q.GetRail(ctx, req.RailCode)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && rail.Status == "retired") {
			return fmt.Errorf("%w: unknown rail %q", ErrValidation, req.RailCode)
		}
		if err != nil {
			return fmt.Errorf("app: loading rail: %w", err)
		}
		accountType := "paybill"
		if rail.Kind == "card" {
			accountType = "merchant" // a card provider's merchant account (task 9.7b-2)
		}
		row, err := q.CreateRailAccount(ctx, store.CreateRailAccountParams{
			ID: id, RailCode: rail.Code, AccountType: accountType, Number: number, DisplayName: name,
			Uses: []string{"vaspro_topups"}, Status: "pending_verification",
			CreatedBy: pgtype.UUID{Bytes: staff, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("app: adding the paybill: %w", err)
		}
		out = railAccountOf(row)
		return nil
	})
	return out, err
}

func railAccountOf(r store.PaymentsRailAccount) RailAccount {
	return RailAccount{ID: r.ID, RailCode: r.RailCode, AccountType: r.AccountType, Number: r.Number, DisplayName: r.DisplayName, Status: r.Status}
}

// SetRailCredential stores one of a VASPRO paybill's credentials
// (ops CLI, task 4.3): sealed under CredentialsKMSKeyID, with a keyed
// fingerprint, retiring the one it replaces. The account goes back to
// pending until it's verified with the new credentials.
func (s *Service) SetRailCredential(ctx context.Context, req SetRailCredentialRequest) error {
	staff, err := s.requireStaff(ctx, req.StaffEmail)
	if err != nil {
		return err
	}
	return s.storeCredential(ctx, staff, req.RailAccountID, req.Kind, req.Secret, true)
}

// storeCredential seals and stores one credential, retiring the one it
// replaces, and returns the account to pending. byStaff: the kind must
// be one staff set (not a registered ID).
func (s *Service) storeCredential(ctx context.Context, staff, railAccountID uuid.UUID, kind string, secret []byte, byStaff bool) error {
	if len(secret) == 0 {
		return fmt.Errorf("%w: the credential is empty", ErrValidation)
	}
	if s.kms == nil || len(s.fpKey) == 0 {
		return errors.New("app: no KMS or fingerprint key for credentials")
	}
	sealed, err := vascrypto.NewEnvelope(s.kms).Seal(ctx, CredentialsKMSKeyID, secret)
	if err != nil {
		return fmt.Errorf("app: sealing the credential: %w", err)
	}
	fingerprint := vascrypto.HMACSign(s.fpKey, secret)
	id, err := ids.New()
	if err != nil {
		return err
	}
	return s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		acct, err := q.GetRailAccountForUpdate(ctx, railAccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no rail account %s", ErrNotFound, railAccountID)
		}
		if err != nil {
			return fmt.Errorf("app: loading the rail account: %w", err)
		}
		set, required := s.credentialKinds(acct.RailCode)
		allowed := set
		if !byStaff {
			allowed = required
		}
		if !slices.Contains(allowed, kind) {
			return fmt.Errorf("%w: a %s account's credential kind must be one of %v", ErrValidation, acct.RailCode, set)
		}
		if _, err := q.RetireActiveRailCredential(ctx, store.RetireActiveRailCredentialParams{
			RailAccountID: acct.ID, Kind: kind, RetiredAt: pgtype.Timestamptz{Time: s.clk.Now(), Valid: true},
		}); err != nil {
			return fmt.Errorf("app: retiring the old credential: %w", err)
		}
		if _, err := q.CreateRailCredential(ctx, store.CreateRailCredentialParams{
			ID: id, RailAccountID: acct.ID, Kind: kind, Ciphertext: sealed,
			KmsKeyID: CredentialsKMSKeyID, Fingerprint: fingerprint, CreatedBy: staff,
		}); err != nil {
			return fmt.Errorf("app: storing the credential: %w", err)
		}
		if _, err := q.SetRailAccountPending(ctx, acct.ID); err != nil {
			return fmt.Errorf("app: returning the account to pending: %w", err)
		}
		return nil
	})
}

// VerifyRailAccount makes a VASPRO paybill active once a test call with
// its stored credentials works (ops CLI, task 4.3; data model §7). A
// refused or failed call leaves it pending (ErrVerificationFailed). If
// the credentials change while the call is in flight, nothing changes.
func (s *Service) VerifyRailAccount(ctx context.Context, staffEmail string, railAccountID uuid.UUID) error {
	staff, err := s.requireStaff(ctx, staffEmail)
	if err != nil {
		return err
	}
	credIDs, railCode, err := s.activeCredentialIDs(ctx, railAccountID)
	if err != nil {
		return err
	}
	if err := s.checkRailCredentials(ctx, railCode, railAccountID); err != nil {
		return err
	}
	return s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.GetRailAccountForUpdate(ctx, railAccountID); err != nil {
			return fmt.Errorf("app: locking the rail account: %w", err)
		}
		now, err := activeIDs(ctx, q, railAccountID, s.required(railCode))
		if err != nil {
			return err
		}
		if !slices.Equal(now, credIDs) {
			return fmt.Errorf("%w: the credentials changed during verification", ErrVerificationFailed)
		}
		at := s.clk.Now()
		row, err := q.SetRailAccountVerified(ctx, store.SetRailAccountVerifiedParams{ID: railAccountID, VerifiedAt: pgtype.Timestamptz{Time: at, Valid: true}})
		if err != nil {
			return fmt.Errorf("app: activating the rail account: %w", err)
		}
		return writeRailAccountVerified(ctx, tx, row, staff, at)
	})
}

// activeCredentialIDs checks the account exists and has every Daraja
// credential, and returns their IDs and the account's rail.
func (s *Service) activeCredentialIDs(ctx context.Context, railAccountID uuid.UUID) ([]uuid.UUID, string, error) {
	var (
		out  []uuid.UUID
		rail string
	)
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		acct, err := q.GetRailAccount(ctx, railAccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no rail account %s", ErrNotFound, railAccountID)
		} else if err != nil {
			return fmt.Errorf("app: loading the rail account: %w", err)
		}
		rail = acct.RailCode
		out, err = activeIDs(ctx, q, railAccountID, s.required(rail))
		return err
	})
	return out, rail, err
}

func (s *Service) required(rail string) []string {
	_, required := s.credentialKinds(rail)
	return required
}

// checkRailCredentials makes the rail's harmless test call with the
// account's stored credentials: Daraja's OAuth, or the card provider's
// own check (task 9.7b-2).
func (s *Service) checkRailCredentials(ctx context.Context, railCode string, railAccountID uuid.UUID) error {
	if code, ok := s.cardProviderOfRail(railCode); ok {
		checker, ok := s.cards[code].(adapters.CardCredentialChecker)
		if !ok {
			return fmt.Errorf("app: no %s adapter to verify with", code)
		}
		if err := checker.CheckCredentials(ctx, railAccountID); err != nil {
			return fmt.Errorf("%w: %w", ErrVerificationFailed, err)
		}
		return nil
	}
	rail, ok := s.rails[railCode]
	if !ok {
		return fmt.Errorf("app: no client for rail %s to verify with", railCode)
	}
	if err := rail.CheckCredentials(ctx, railAccountID); err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationFailed, err)
	}
	return nil
}

// RegisterCardNotifications registers VASPRO's notification URL with a
// card provider that needs it registered (Pesapal's IPN, task 9.7b-2)
// and stores the ID its orders name, sealed with the account's other
// credentials. The account stays pending until it's verified.
func (s *Service) RegisterCardNotifications(ctx context.Context, staffEmail string, railAccountID uuid.UUID) error {
	staff, err := s.requireStaff(ctx, staffEmail)
	if err != nil {
		return err
	}
	_, railCode, err := s.railOfAccountForOps(ctx, railAccountID)
	if err != nil {
		return err
	}
	code, ok := s.cardProviderOfRail(railCode)
	if !ok {
		return fmt.Errorf("%w: %s isn't a card provider's rail", ErrValidation, railCode)
	}
	reg, ok := s.cards[code].(adapters.CardNotificationRegistrar)
	if !ok {
		return fmt.Errorf("%w: %s needs no notification URL registered", ErrValidation, code)
	}
	if s.cbBase == "" || len(s.cbSecret) == 0 {
		return errors.New("app: no callback base URL or secret to register")
	}
	id, err := reg.RegisterNotifications(ctx, railAccountID, s.cbBase+"/v1/payments/callbacks/cards/"+code+"/"+CardCallbackToken(s.cbSecret, code))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerificationFailed, err)
	}
	return s.storeCredential(ctx, staff, railAccountID, "ipn_id", []byte(id), false)
}

// railOfAccountForOps loads a rail account as payments_system.
func (s *Service) railOfAccountForOps(ctx context.Context, railAccountID uuid.UUID) (uuid.UUID, string, error) {
	var rail string
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		acct, err := store.New(tx).GetRailAccount(ctx, railAccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no rail account %s", ErrNotFound, railAccountID)
		}
		rail = acct.RailCode
		return err
	})
	return railAccountID, rail, err
}

// activeIDs returns the account's active credential IDs, in kind order,
// and refuses an account missing any it needs.
func activeIDs(ctx context.Context, q *store.Queries, railAccountID uuid.UUID, required []string) ([]uuid.UUID, error) {
	creds, err := q.ListActiveRailCredentials(ctx, railAccountID)
	if err != nil {
		return nil, fmt.Errorf("app: loading credentials: %w", err)
	}
	have := map[string]bool{}
	out := make([]uuid.UUID, len(creds))
	for i, c := range creds {
		have[c.Kind] = true
		out[i] = c.ID
	}
	for _, k := range required {
		if !have[k] {
			return nil, fmt.Errorf("%w: the account has no %s yet", ErrValidation, k)
		}
	}
	return out, nil
}

func writeRailAccountVerified(ctx context.Context, tx pgx.Tx, row store.PaymentsRailAccount, staff uuid.UUID, at time.Time) error {
	eventID, err := ids.New()
	if err != nil {
		return err
	}
	data := map[string]any{
		"rail_account_id": row.ID, "rail_code": row.RailCode, "account_type": row.AccountType,
		"number": row.Number, "uses": row.Uses, "verified_by": staff, "verified_at": at,
	}
	tenant := uuid.Nil
	if row.TenantID.Valid {
		tenant = uuid.UUID(row.TenantID.Bytes)
		data["tenant_id"] = tenant
	}
	env, err := platformevents.New(eventID, "rail_account.verified", 1, tenant, at, "", data)
	if err != nil {
		return fmt.Errorf("app: building rail_account.verified: %w", err)
	}
	return outbox.Write(ctx, tx, "rail_account", row.ID, env)
}

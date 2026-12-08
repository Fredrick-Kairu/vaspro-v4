package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/environment"
	platformevents "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/packs"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/store"
)

// CardTokensKMSKeyID seals saved cards' provider tokens (task 9.7b).
const CardTokensKMSKeyID = "payments-card-tokens" //nolint:gosec // G101: a KMS key's name, not a credential

// cardExpiry is how long a card intent waits for the payer before the
// sweep asks the provider: a hosted page with 3-D Secure takes longer
// than an STK prompt.
const cardExpiry = 30 * time.Minute

// CardTopup is a card payment just started: where to send the payer.
type CardTopup struct {
	Topup
	Provider    string
	FeeMinor    int64 // what the payer pays on top, where VASPRO adds it (OQ-51)
	RedirectURL string
}

// Card is a saved card as the dashboard shows it: no token.
type Card struct {
	ID        uuid.UUID
	Provider  string
	Brand     string
	Last4     string
	ExpMonth  int
	ExpYear   int
	Status    string // active, or expired past its month
	CreatedAt time.Time
}

// CardCallbackToken is the path token on a provider's callback URL:
// HMAC-SHA256 of "card:<provider>" under the callback secret, in hex.
func CardCallbackToken(secret []byte, provider string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("card:" + provider))
	return hex.EncodeToString(m.Sum(nil))
}

// cardTarget is what a card payment is for.
type cardTarget struct {
	invoice   *invoiceTarget
	save      bool
	by        *uuid.UUID
	savedCard *uuid.UUID
	// email is the payer's, for the provider (task 9.7b-2): the
	// signed-in user's, or the invoice's billing email on Pay now.
	email string
}

// liveProvider is the provider new card payments use (OQ-51): live
// only, so the sandbox's fake never takes live money.
func (s *Service) liveProvider() (adapters.CardProvider, error) {
	s.cardMu.RLock()
	code := s.liveCard
	s.cardMu.RUnlock()
	p, ok := s.cards[code]
	if !ok {
		return nil, fmt.Errorf("%w: no live card provider", ErrTopupUnavailable)
	}
	if err := adapters.CheckCardProvider(p, environment.Live); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTopupUnavailable, err)
	}
	return p, nil
}

// StartCardTopup tops up the main wallet by card on the live provider's
// hosted page (task 9.7b-1): billing:manage; saving the card for
// auto-pay needs a fresh step-up and is consent from this user (OQ-51).
// The payer is asked the amount plus any fee VASPRO adds for the
// provider (OQ-51); the base amount is what's credited.
func (s *Service) StartCardTopup(ctx context.Context, user, session, tenant uuid.UUID, idempotencyKey string, amountMinor int64, save bool) (CardTopup, error) {
	info, err := s.requireTenant(ctx, user, tenant, PermBillingManage)
	if err != nil {
		return CardTopup{}, err
	}
	if save {
		if err := s.requireStepUp(ctx, user, session); err != nil {
			return CardTopup{}, err
		}
	}
	if amountMinor <= 0 {
		return CardTopup{}, fmt.Errorf("%w: the amount must be more than 0", ErrValidation)
	}
	pack, ok := s.packs[info.CountryCode]
	if !ok {
		return CardTopup{}, fmt.Errorf("%w: no pack for %s", ErrTopupUnavailable, info.CountryCode)
	}
	email, err := s.identity.UserEmail(ctx, user)
	if err != nil {
		return CardTopup{}, fmt.Errorf("app: the payer's email: %w", err)
	}
	return s.startCard(ctx, tenant, pack, info.Currency, idempotencyKey, amountMinor, cardTarget{save: save, by: &user, email: email})
}

// PayInvoiceCheckoutByCard pays a Pay now link by card (task 9.7b-1):
// the balance as it is (cards take cents), plus any fee VASPRO adds; no
// card is saved there (no signed-in user, OQ-51). The link's attempts
// are shared with M-Pesa's.
func (s *Service) PayInvoiceCheckoutByCard(ctx context.Context, token, idempotencyKey string) (CardTopup, error) {
	l, err := s.resolveInvoiceLink(ctx, token)
	if err != nil {
		return CardTopup{}, err
	}
	switch l.State {
	case "paid":
		return CardTopup{}, ErrCheckoutPaid
	case "void", "expired":
		return CardTopup{}, fmt.Errorf("%w: the link is %s", ErrNotFound, l.State)
	}
	prefix := invoiceKeyPrefix(token)
	var attempts int64
	if err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		attempts, err = store.New(tx).CountInvoiceCheckoutAttempts(ctx, prefix)
		return err
	}); err != nil {
		return CardTopup{}, err
	}
	if attempts >= maxCheckoutTries {
		return CardTopup{}, ErrTooManyAttempts
	}
	pack, ok := s.packs[l.CountryCode]
	if !ok {
		return CardTopup{}, fmt.Errorf("%w: no pack for %s", ErrTopupUnavailable, l.CountryCode)
	}
	return s.startCard(ctx, l.TenantID, pack, l.Currency, prefix+idempotencyKey, l.OutstandingMinor,
		cardTarget{invoice: &invoiceTarget{id: l.InvoiceID, credits: l.Credits}, email: l.BillingEmail})
}

// startCard records a card intent (a replayed key returns it), then
// creates the provider's hosted page and records its reference.
func (s *Service) startCard(ctx context.Context, tenant uuid.UUID, pack *packs.Pack, currency, key string, amountMinor int64, target cardTarget) (CardTopup, error) {
	if key == "" {
		return CardTopup{}, fmt.Errorf("%w: an idempotency key is required", ErrValidation)
	}
	provider, err := s.liveProvider()
	if err != nil {
		return CardTopup{}, err
	}
	if target.save && !provider.SavedCards() {
		return CardTopup{}, fmt.Errorf("%w: %s doesn't save cards", ErrValidation, provider.Code())
	}
	fee, ok := pack.Cards.Fee(provider.Code(), amountMinor)
	if !ok {
		return CardTopup{}, fmt.Errorf("%w: no fee rate for %s in %s's pack yet", ErrTopupUnavailable, provider.Code(), pack.CountryCode)
	}
	rules, _ := pack.Cards.Provider(provider.Code())
	intent, replayed, err := s.recordCardIntent(ctx, tenant, rules.Rail, provider.Code(), currency, key, amountMinor, fee, target)
	if err != nil || replayed {
		return CardTopup{Topup: topupOf(intent), Provider: provider.Code(), FeeMinor: fee}, err
	}
	checkout, err := provider.CreateHostedCheckout(ctx, adapters.CardCheckoutRequest{
		IntentID: intent.ID, Reference: intent.ID.String(), AmountMinor: amountMinor + fee, Currency: currency,
		Description: description(target.invoice), ReturnURL: s.coBase + "/pay/card/return/" + intent.ID.String(),
		CallbackURL: s.cbBase + "/v1/payments/callbacks/cards/" + provider.Code() + "/" + CardCallbackToken(s.cbSecret, provider.Code()),
		SaveCard:    target.save, PayerEmail: target.email,
	})
	if err != nil {
		s.log.WarnContext(ctx, "payments: creating a card checkout failed", "intent_id", intent.ID, "provider", provider.Code(), "error", err)
		failed, ferr := s.endIntent(ctx, intent, domain.IntentFailed, "", string(problem.PAY6507))
		if ferr != nil {
			return CardTopup{}, ferr
		}
		return CardTopup{Topup: topupOf(failed), Provider: provider.Code(), FeeMinor: fee}, fmt.Errorf("%w: %w", ErrTopupUnavailable, err)
	}
	if err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).MarkCardIntentPending(ctx, store.MarkCardIntentPendingParams{ID: intent.ID, ProviderReference: text(checkout.ProviderReference)})
		return err
	}); err != nil {
		return CardTopup{}, fmt.Errorf("app: recording the checkout: %w", err)
	}
	top, err := s.loadTopup(ctx, tenant, intent.ID)
	return CardTopup{Topup: top, Provider: provider.Code(), FeeMinor: fee, RedirectURL: checkout.RedirectURL}, err
}

func (s *Service) recordCardIntent(ctx context.Context, tenant uuid.UUID, rail, provider, currency, key string, amountMinor, fee int64,
	target cardTarget) (intent store.PaymentsPaymentIntent, replayed bool, err error) {
	err = s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		prev, err := q.GetPaymentIntentByIdempotencyKey(ctx, store.GetPaymentIntentByIdempotencyKeyParams{TenantID: tenant, IdempotencyKey: key})
		if err == nil {
			if prev.AmountMinor != amountMinor || prev.Method != "card" {
				return fmt.Errorf("%w: key %q", ErrIdempotencyConflict, key)
			}
			intent, replayed = prev, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("app: loading the payment: %w", err)
		}
		account, err := q.GetActiveTopupRailAccount(ctx, rail)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no verified merchant account on %s", ErrTopupUnavailable, rail)
		}
		if err != nil {
			return err
		}
		number, err := s.ensureTopupAccount(ctx, q, tenant, account.ID)
		if err != nil {
			return err
		}
		id, err := ids.New()
		if err != nil {
			return err
		}
		now := s.clk.Now()
		params := store.CreateCardIntentParams{
			ID: id, TenantID: tenant, Purpose: store.PaymentsIntentPurposeWalletTopup, RailAccountID: account.ID,
			AmountMinor: amountMinor, Currency: currency, AccountReference: number, IdempotencyKey: key,
			ExpiresAt: now.Add(cardExpiry), CreatedAt: now, CardProvider: text(provider), FeeMinor: fee, SaveCard: target.save,
		}
		if target.by != nil {
			params.RequestedBy = pgtype.UUID{Bytes: *target.by, Valid: true}
		}
		if target.savedCard != nil {
			params.CardPaymentMethodID = pgtype.UUID{Bytes: *target.savedCard, Valid: true}
		}
		if target.invoice != nil {
			params.Purpose, params.InvoiceID, params.Credits = store.PaymentsIntentPurposeInvoice, pgtype.UUID{Bytes: target.invoice.id, Valid: true}, text(target.invoice.credits)
		}
		intent, err = q.CreateCardIntent(ctx, params)
		return err
	})
	return intent, replayed, err
}

// HandleCardCallback is a provider's notification (task 9.7b-1): the
// path token, then the provider's signature where it signs, then VASPRO
// asks the provider about the payment it names. A payment VASPRO doesn't
// know is acknowledged and ignored. The answer is what the provider
// expects back (Pesapal's and DPO's own, task 9.7b-2).
func (s *Service) HandleCardCallback(ctx context.Context, provider, token string, n adapters.CardNotification) (adapters.CardAck, error) {
	p, ok := s.cards[provider]
	if !ok || !hmac.Equal([]byte(token), []byte(CardCallbackToken(s.cbSecret, provider))) {
		return adapters.CardAck{}, fmt.Errorf("%w: not a card provider's callback", ErrBadCallback)
	}
	w, err := p.ParseWebhook(ctx, n)
	if err != nil {
		return adapters.CardAck{}, fmt.Errorf("%w: %w", ErrBadCallback, err)
	}
	var intent store.PaymentsPaymentIntent
	err = s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		intent, err = store.New(tx).GetCardIntentByReference(ctx, store.GetCardIntentByReferenceParams{CardProvider: text(provider), ProviderReference: text(w.ProviderReference)})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.WarnContext(ctx, "payments: a card notification for a payment VASPRO doesn't know", "provider", provider)
		return w.Ack, nil
	}
	if err != nil {
		return adapters.CardAck{}, err
	}
	return w.Ack, s.verifyCard(ctx, intent)
}

// VerifyCardPayment asks the provider about a card payment (the payer's
// return page, task 9.7b-1) and applies what it says.
func (s *Service) VerifyCardPayment(ctx context.Context, intentID uuid.UUID) (Topup, error) {
	var intent store.PaymentsPaymentIntent
	err := s.pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		intent, err = store.New(tx).GetPaymentIntent(ctx, intentID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && intent.Method != "card") {
		return Topup{}, fmt.Errorf("%w: no such card payment", ErrNotFound)
	}
	if err != nil {
		return Topup{}, err
	}
	if err := s.verifyCard(ctx, intent); err != nil {
		return Topup{}, err
	}
	return s.loadTopup(ctx, intent.TenantID, intent.ID)
}

// verifyCard asks the intent's provider and applies the answer: nothing
// is ever applied on a redirect or notification alone.
func (s *Service) verifyCard(ctx context.Context, intent store.PaymentsPaymentIntent) error {
	if !intent.ProviderReference.Valid || isFinal(intent.Status) {
		return nil
	}
	p, ok := s.cards[intent.CardProvider.String]
	if !ok {
		return fmt.Errorf("app: card provider %s isn't configured", intent.CardProvider.String)
	}
	res, err := p.VerifyPayment(ctx, intent.ProviderReference.String)
	if err != nil {
		return fmt.Errorf("app: asking %s about a payment: %w", p.Code(), err)
	}
	return s.applyCard(ctx, intent, res)
}

func isFinal(s store.PaymentsIntentStatus) bool {
	return s == store.PaymentsIntentStatusSucceeded || s == store.PaymentsIntentStatusFailed ||
		s == store.PaymentsIntentStatusExpired || s == store.PaymentsIntentStatusCancelled
}

// cardErrorCode is a declined payment's catalogue code.
func cardErrorCode(failure string) problem.Code {
	switch failure {
	case "insufficient_funds":
		return problem.PAY6505
	case "cancelled_by_payer":
		return problem.PAY6503
	}
	return problem.PAY6507
}

// applyCard applies the provider's answer, once, under the intent's
// lock: a success completes the intent and records a matched notice for
// the base amount (posted after commit by the same path as M-Pesa's, so
// an invoice's payment reaches billing); a requested card is saved,
// sealed; a different amount than asked opens amount_mismatch.
func (s *Service) applyCard(ctx context.Context, intent store.PaymentsPaymentIntent, res adapters.CardPayment) error {
	if res.Status == adapters.CardPending {
		return nil
	}
	var notice *store.PaymentsCollectionNotice
	err := s.pool.WithTenantTx(ctx, intent.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		cur, err := q.GetPaymentIntentForUpdate(ctx, intent.ID)
		if err != nil {
			return err
		}
		if isFinal(cur.Status) {
			return nil
		}
		now := s.clk.Now()
		if res.Status != adapters.CardSucceeded {
			status := store.PaymentsIntentStatusFailed
			if res.Status == adapters.CardCancelled {
				status = store.PaymentsIntentStatusCancelled
			}
			ended, err := q.CompletePaymentIntent(ctx, store.CompletePaymentIntentParams{
				ID: cur.ID, Status: status, ResultCode: text(res.FailureCode), ErrorCode: text(string(cardErrorCode(res.FailureCode))),
				CompletedAt: pgtype.Timestamptz{Time: now, Valid: true},
			})
			if err != nil {
				return err
			}
			return s.writeIntentEvent(ctx, tx, ended, 0, false)
		}
		paid, err := q.CompletePaymentIntent(ctx, store.CompletePaymentIntentParams{
			ID: cur.ID, Status: store.PaymentsIntentStatusSucceeded, RailReceipt: text(res.ProviderReference),
			ResultCode: text("0"), CompletedAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		if err != nil {
			return err
		}
		credited := res.PaidMinor - cur.FeeMinor
		if res.PaidMinor != cur.AmountMinor+cur.FeeMinor || res.Currency != cur.Currency {
			if err := s.openException(ctx, q, cur, "amount_mismatch"); err != nil {
				return err
			}
		}
		if credited > 0 && res.Currency == cur.Currency {
			id, err := ids.New()
			if err != nil {
				return err
			}
			raw, _ := json.Marshal(map[string]any{"provider": cur.CardProvider.String, "reference": res.ProviderReference, "paid_minor": res.PaidMinor})
			n, err := q.InsertCollectionNotice(ctx, store.InsertCollectionNoticeParams{
				ID: id, RailAccountID: cur.RailAccountID, RailReceipt: res.ProviderReference, TransactionType: text("card"),
				AmountMinor: credited, Currency: cur.Currency, BillRef: text(cur.AccountReference), PaidAt: now,
				PaymentIntentID: pgtype.UUID{Bytes: cur.ID, Valid: true}, MatchStatus: "matched",
				MatchedTenantID: pgtype.UUID{Bytes: cur.TenantID, Valid: true}, Raw: raw,
			})
			switch {
			case err == nil:
				notice = &n
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
		}
		if cur.SaveCard && res.Card != nil {
			if err := s.saveCard(ctx, q, cur, *res.Card, now); err != nil {
				return err
			}
		}
		return s.writeIntentEvent(ctx, tx, paid, res.PaidMinor, false)
	})
	if err != nil {
		return err
	}
	if notice != nil {
		rail, err := s.railOfAccount(ctx, notice.RailAccountID)
		if err == nil {
			s.postNotice(ctx, *notice, rail)
		}
	}
	return nil
}

// saveCard seals the provider's token and keeps what shows the card,
// with the consent of the user who started the payment.
func (s *Service) saveCard(ctx context.Context, q *store.Queries, intent store.PaymentsPaymentIntent, c adapters.SavedCard, now time.Time) error {
	sealed, err := vascrypto.NewEnvelope(s.kms).Seal(ctx, CardTokensKMSKeyID, []byte(c.Token))
	if err != nil {
		return fmt.Errorf("app: sealing a card's token: %w", err)
	}
	id, err := ids.New()
	if err != nil {
		return err
	}
	_, err = q.InsertCardPaymentMethod(ctx, store.InsertCardPaymentMethodParams{
		ID: id, TenantID: intent.TenantID, Environment: string(environment.Live), Provider: intent.CardProvider.String,
		TokenCiphertext: sealed, KmsKeyID: CardTokensKMSKeyID, Brand: c.Brand, Last4: c.Last4,
		ExpMonth: int16(c.ExpMonth), ExpYear: int16(c.ExpYear), //nolint:gosec // G115: a month and a year
		FirstIntentID: intent.ID, ConsentedBy: uuid.UUID(intent.RequestedBy.Bytes), ConsentedAt: now, PayerEmail: text(c.Email),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // saved already
	}
	return err
}

// expired: a card is good through the end of its expiry month.
func expired(month, year int, now time.Time) bool {
	return now.UTC().After(time.Date(year, time.Month(month)+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Nanosecond))
}

// ListCards is the account's saved cards (billing:read), never a token.
func (s *Service) ListCards(ctx context.Context, user, tenant uuid.UUID) ([]Card, error) {
	if _, err := s.requireTenant(ctx, user, tenant, PermBillingRead); err != nil {
		return nil, err
	}
	var out []Card
	now := s.clk.Now()
	err := s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListCardPaymentMethods(ctx)
		for _, r := range rows {
			c := Card{ID: r.ID, Provider: r.Provider, Brand: r.Brand, Last4: r.Last4, ExpMonth: int(r.ExpMonth), ExpYear: int(r.ExpYear),
				Status: r.Status, CreatedAt: r.CreatedAt}
			if c.Status == "active" && expired(c.ExpMonth, c.ExpYear, now) {
				c.Status = "expired"
			}
			out = append(out, c)
		}
		return err
	})
	return out, err
}

// RemoveCard removes a saved card (billing:manage, fresh step-up; OQ-51).
func (s *Service) RemoveCard(ctx context.Context, user, session, tenant, id uuid.UUID) error {
	if _, err := s.requireTenant(ctx, user, tenant, PermBillingManage); err != nil {
		return err
	}
	if err := s.requireStepUp(ctx, user, session); err != nil {
		return err
	}
	return s.pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).RemoveCardPaymentMethod(ctx, store.RemoveCardPaymentMethodParams{ID: id, RemovedAt: pgtype.Timestamptz{Time: s.clk.Now(), Valid: true}})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no card %s", ErrNotFound, id)
		}
		return err
	})
}

// cardChargeRequested is billing's card_charge.requested.
type cardChargeRequested struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	InvoiceID   uuid.UUID `json:"invoice_id"`
	CardID      uuid.UUID `json:"card_id"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	Credits     string    `json:"credits"`
	Number      string    `json:"number"`
	// Attempt is a dunning step's retry (task 9.8): charged once per
	// invoice and attempt; absent on auto-pay's first try.
	Attempt string `json:"attempt"`
}

// HandleCardChargeRequested is auto-pay by card (task 9.7b-1): billing
// asks for an invoice's balance from a saved card; payments charges it,
// merchant-initiated, once per invoice (the intent's key), through the
// provider that saved it. A card that isn't the account's, or is
// removed or expired, is refused and logged; a declined charge leaves
// the invoice to Pay now, as billing does when nothing comes back.
func (s *Service) HandleCardChargeRequested(ctx context.Context, raw []byte) error {
	var env platformevents.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.ID == uuid.Nil {
		s.log.WarnContext(ctx, "payments: dropping an unreadable card charge request")
		return nil
	}
	var ev cardChargeRequested
	if err := json.Unmarshal(env.Data, &ev); err != nil || ev.TenantID != env.TenantID || ev.AmountMinor <= 0 ||
		(ev.Credits != "receivable" && ev.Credits != "main_wallet") {
		s.log.WarnContext(ctx, "payments: dropping a card charge request that doesn't add up", "event_id", env.ID)
		return nil
	}
	var card store.PaymentsCardPaymentMethod
	err := s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		card, err = store.New(tx).GetCardPaymentMethod(ctx, ev.CardID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (card.Status != "active" || expired(int(card.ExpMonth), int(card.ExpYear), s.clk.Now()))) {
		s.log.WarnContext(ctx, "payments: auto-pay's card isn't usable; the invoice is left to Pay now",
			"tenant_id", ev.TenantID, "invoice_id", ev.InvoiceID, "card_id", ev.CardID)
		return nil
	}
	if err != nil {
		return err
	}
	p, ok := s.cards[card.Provider]
	if !ok || adapters.CheckCardProvider(p, environment.Live) != nil || !p.SavedCards() {
		return fmt.Errorf("app: card provider %s isn't configured for saved cards", card.Provider)
	}
	token, err := vascrypto.NewEnvelope(s.kms).Open(ctx, card.KmsKeyID, card.TokenCiphertext)
	if err != nil {
		return fmt.Errorf("app: opening a card's token: %w", err)
	}
	var pack *packs.Pack
	for _, pk := range s.packs {
		if pk.Currency.Code == ev.Currency {
			pack = pk
		}
	}
	if pack == nil {
		return fmt.Errorf("app: no pack for %s", ev.Currency)
	}
	fee, ok := pack.Cards.Fee(card.Provider, ev.AmountMinor)
	if !ok {
		s.log.WarnContext(ctx, "payments: no fee rate for auto-pay's card provider; the invoice is left to Pay now", "provider", card.Provider)
		return nil
	}
	rules, _ := pack.Cards.Provider(card.Provider)
	cardID := card.ID
	intent, replayed, err := s.recordCardIntent(ctx, ev.TenantID, rules.Rail, card.Provider, ev.Currency, chargeKey(ev),
		ev.AmountMinor, fee, cardTarget{invoice: &invoiceTarget{id: ev.InvoiceID, credits: ev.Credits}, savedCard: &cardID})
	if err != nil {
		return err
	}
	if replayed && intent.ProviderReference.Valid {
		return s.verifyCard(ctx, intent)
	}
	res, err := p.ChargeSaved(ctx, string(token), adapters.CardChargeRequest{IntentID: intent.ID, Reference: intent.ID.String(),
		AmountMinor: ev.AmountMinor + fee, Currency: ev.Currency, PayerEmail: card.PayerEmail.String})
	if err != nil {
		return fmt.Errorf("app: charging a saved card: %w", err)
	}
	if err := s.pool.WithTenantTx(ctx, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := store.New(tx).MarkCardIntentPending(ctx, store.MarkCardIntentPendingParams{ID: intent.ID, ProviderReference: text(res.ProviderReference)})
		return err
	}); err != nil {
		return err
	}
	intent.ProviderReference = text(res.ProviderReference)
	intent.Status = store.PaymentsIntentStatusPending
	return s.applyCard(ctx, intent, res)
}

// chargeKey is a saved card's charge's key: once per invoice, and once
// per dunning step's retry of it (task 9.8).
func chargeKey(ev cardChargeRequested) string {
	key := "auto_pay_card:" + ev.InvoiceID.String()
	if ev.Attempt != "" {
		key += ":" + ev.Attempt
	}
	return key
}

// settleCard is the sweep for a card payment nobody told VASPRO about:
// ask the provider; still nothing past the give-up time, expired.
func (s *Service) settleCard(ctx context.Context, in store.PaymentsPaymentIntent, now time.Time) (expired, queried bool, err error) {
	if err := s.verifyCard(ctx, in); err != nil {
		s.log.WarnContext(ctx, "payments: asking a card provider failed", "intent_id", in.ID, "error", err)
	}
	cur, err := s.loadTopup(ctx, in.TenantID, in.ID)
	if err != nil {
		return false, true, err
	}
	if cur.Status != string(store.PaymentsIntentStatusPending) || !now.After(in.ExpiresAt.Add(s.giveUp)) {
		return false, true, nil
	}
	_, err = s.endIntent(ctx, in, domain.IntentExpired, "", string(problem.PAY6508))
	return err == nil, true, err
}

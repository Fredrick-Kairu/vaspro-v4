package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// AutoBuy is the purchase a message's token hold, or its campaign
// batch's, made first through the wallet's auto-buy rule (task 8.2b,
// OQ-36): shown on the message and in its timeline, so a purchase is
// never a silent one. Currency is the wallet's (XTS for sandbox money).
type AutoBuy struct {
	Tokens        decimal.Decimal
	CostMinor     int64
	Currency      string
	TransactionID uuid.UUID
	At            time.Time
}

// recordAutoBuy stores what a hold bought, for one message or one batch,
// in the transaction that stores the message or batch.
func recordAutoBuy(ctx context.Context, q *store.Queries, tenant uuid.UUID, message, batch *uuid.UUID, b *adapters.AutoBuy, currency string, at time.Time) (*AutoBuy, error) {
	if b == nil {
		return nil, nil
	}
	id, err := ids.New()
	if err != nil {
		return nil, err
	}
	if err := q.InsertAutoBuy(ctx, store.InsertAutoBuyParams{
		ID: id, TenantID: tenant, MessageID: optUUID(message), BatchID: optUUID(batch),
		Tokens: numeric(b.Tokens), CostMinor: b.CostMinor, Currency: currency, TransactionID: b.TransactionID, CreatedAt: at,
	}); err != nil {
		return nil, fmt.Errorf("app: recording the auto-buy: %w", err)
	}
	return &AutoBuy{Tokens: b.Tokens, CostMinor: b.CostMinor, Currency: currency, TransactionID: b.TransactionID, At: at}, nil
}

// autoBuyFor is the purchase that paid for a message, if any: its own
// hold's, or its batch's.
func autoBuyFor(ctx context.Context, q *store.Queries, message uuid.UUID) (*AutoBuy, error) {
	r, err := q.AutoBuyForMessage(ctx, uuidOf(message))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("app: reading the message's auto-buy: %w", err)
	}
	tokens, err := decimal.NewFromString(numericText(r.Tokens))
	if err != nil {
		return nil, err
	}
	return &AutoBuy{Tokens: tokens, CostMinor: r.CostMinor, Currency: r.Currency, TransactionID: r.TransactionID, At: r.CreatedAt}, nil
}

func optUUID(u *uuid.UUID) pgtype.UUID {
	if u == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *u, Valid: true}
}

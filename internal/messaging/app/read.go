package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
)

// Message is a message as the API shows it.
type Message struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	To          string // empty once redacted, or for an invalid number
	Network     string
	SenderID    string
	Text        string // empty once redacted
	Purpose     string
	Encoding    string
	Segments    int
	Tokens      decimal.Decimal
	Status      string
	ReasonCode  string
	ClientRef   string
	CampaignID  uuid.UUID
	SendAfter   time.Time
	SentAt      time.Time
	FinalAt     time.Time
	CreatedAt   time.Time
	Redacted    bool
	Environment string // live or sandbox (task 7.13)
	// ExplorerUser sent it from the API explorer (task 8.3).
	ExplorerUser uuid.UUID
	// AutoBuy is the purchase that paid for it, when its hold (or its
	// batch's) bought tokens first (task 8.2b).
	AutoBuy *AutoBuy
}

func toMessage(r store.MessagingMessage) Message {
	m := Message{
		ID: r.ID, TenantID: r.TenantID, To: r.Recipient.String, Network: r.Network.String, SenderID: r.SenderID, Text: r.Text.String,
		Purpose: r.Purpose, Encoding: r.Encoding, Segments: int(r.Segments), Status: string(r.Status),
		ReasonCode: r.ReasonCode.String, ClientRef: r.ClientRef.String, CreatedAt: r.CreatedAt, Redacted: r.RedactedAt.Valid,
		Environment: r.Environment, ExplorerUser: uuid.UUID(r.ExplorerUserID.Bytes),
	}
	if d, err := decimal.NewFromString(numericText(r.Tokens)); err == nil {
		m.Tokens = d
	}
	if r.CampaignID.Valid {
		m.CampaignID = r.CampaignID.Bytes
	}
	m.SendAfter, m.SentAt, m.FinalAt = r.SendAfter.Time, r.SentAt.Time, r.FinalAt.Time
	return m
}

func numericText(n pgtype.Numeric) string {
	v, err := n.Value()
	if s, ok := v.(string); ok && err == nil {
		return s
	}
	return "0"
}

// GetMessage is one of the account's messages.
func (s *Service) GetMessage(ctx context.Context, c Caller, tenant, id uuid.UUID) (Message, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return Message{}, err
	}
	var (
		row store.MessagingMessage
		ab  *AutoBuy
	)
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if row, err = q.GetMessage(ctx, id); err != nil {
			return err
		}
		ab, err = autoBuyFor(ctx, q, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(row.Environment)) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, fmt.Errorf("app: reading the message: %w", err)
	}
	m := toMessage(row)
	m.AutoBuy = ab
	return m, nil
}

// ListFilter narrows a list of messages.
type ListFilter struct {
	Status     string
	CampaignID uuid.UUID
	ClientRef  string
	Cursor     string
	Limit      int // 1–100; 0 is 50
	// Environment narrows a dashboard user's list (live, sandbox, or ""
	// for both); an API client sees only its own (task 7.13).
	Environment string
}

// MessagePage is a page of messages, newest first.
type MessagePage struct {
	Messages   []Message
	NextCursor string
}

var statuses = []string{"accepted", "queued", "sent", "delivered", "failed", "expired", "rejected"}

// ListMessages pages through the account's messages, newest first.
func (s *Service) ListMessages(ctx context.Context, c Caller, tenant uuid.UUID, f ListFilter) (MessagePage, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return MessagePage{}, err
	}
	switch {
	case f.Limit == 0:
		f.Limit = 50
	case f.Limit < 1 || f.Limit > 100:
		return MessagePage{}, fmt.Errorf("%w: limit is 1 to 100", ErrValidation)
	}
	env, err := envFilter(c, f.Environment)
	if err != nil {
		return MessagePage{}, err
	}
	p := store.ListMessagesParams{PageSize: int32(f.Limit) + 1, ClientRef: text(f.ClientRef), Environment: text(env)} //nolint:gosec // ≤ 101
	if f.Status != "" {
		if !contains(statuses, f.Status) {
			return MessagePage{}, fmt.Errorf("%w: status %q", ErrValidation, f.Status)
		}
		p.Status = store.NullMessagingMessageStatus{MessagingMessageStatus: store.MessagingMessageStatus(f.Status), Valid: true}
	}
	if f.CampaignID != uuid.Nil {
		p.CampaignID = pgtype.UUID{Bytes: f.CampaignID, Valid: true}
	}
	if f.Cursor != "" {
		at, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return MessagePage{}, err
		}
		p.BeforeCreatedAt = pgtype.Timestamptz{Time: at, Valid: true}
		p.BeforeID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var rows []store.MessagingMessage
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListMessages(ctx, p)
		return err
	})
	if err != nil {
		return MessagePage{}, fmt.Errorf("app: listing messages: %w", err)
	}
	var page MessagePage
	if len(rows) > f.Limit {
		rows = rows[:f.Limit]
		last := rows[len(rows)-1]
		page.NextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	for _, r := range rows {
		page.Messages = append(page.Messages, toMessage(r))
	}
	return page, nil
}

func encodeCursor(at time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id.String()))
}

func decodeCursor(c string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err == nil {
		at, id, ok := strings.Cut(string(b), "|")
		if ok {
			t, terr := time.Parse(time.RFC3339Nano, at)
			u, uerr := uuid.Parse(id)
			if terr == nil && uerr == nil {
				return t, u, nil
			}
		}
	}
	return time.Time{}, uuid.Nil, fmt.Errorf("%w: a cursor this API didn't give", ErrValidation)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

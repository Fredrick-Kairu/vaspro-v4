package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// NotificationFilter narrows a page of notifications.
type NotificationFilter struct {
	Unread      bool
	Environment string // "" for both
	Cursor      string
	Limit       int
}

// Notification is one change of a network's state, as the dashboard
// lists it.
type Notification struct {
	ID            uuid.UUID
	ApplicationID uuid.UUID
	ItemID        uuid.UUID
	Reference     *string
	Kind          domain.Kind
	Environment   string
	Network       string
	Label         *string
	FromState     domain.State
	ToState       domain.State
	Event         string
	Reason        *string
	ChangedAt     time.Time
	ReadAt        *time.Time
}

// NotificationPage is one page of notifications.
type NotificationPage struct {
	Notifications []Notification
	NextCursor    string
}

// authorizeDashboard is authorize for the dashboard's own operations: an
// API client is refused (it has webhooks).
func (s *Service) authorizeDashboard(ctx context.Context, c Caller, tenant uuid.UUID, perm string) error {
	if c.IsClient() {
		if c.ClientTenant != tenant {
			return ErrNotFound
		}
		return ErrPermissionDenied
	}
	return s.authorize(ctx, c, tenant, perm)
}

// ListNotifications is a page of the account's notifications, newest
// first (task 10.6). Needs applications:read.
func (s *Service) ListNotifications(ctx context.Context, c Caller, tenant uuid.UUID, f NotificationFilter) (NotificationPage, error) {
	if err := s.authorizeDashboard(ctx, c, tenant, PermRead); err != nil {
		return NotificationPage{}, err
	}
	p := store.ListNotificationsParams{UnreadOnly: f.Unread}
	switch f.Environment {
	case "":
	case EnvLive, EnvSandbox:
		p.Environment = pgtype.Text{String: f.Environment, Valid: true}
	default:
		return NotificationPage{}, refuse(problem.VAL4000, "environment is live or sandbox")
	}
	limit := f.Limit
	if limit == 0 {
		limit = defaultPageSize
	}
	if limit < 1 || limit > maxPageSize {
		return NotificationPage{}, refuse(problem.VAL4000, "limit is 1 to %d", maxPageSize)
	}
	p.Max = int32(limit + 1) //nolint:gosec // limit is 1 to 100
	if f.Cursor != "" {
		at, id, err := parseCursor(f.Cursor)
		if err != nil {
			return NotificationPage{}, refuse(problem.VAL4000, "the cursor isn't one this list gave")
		}
		p.BeforeAt = pgtype.Timestamptz{Time: at, Valid: true}
		p.BeforeID = pgtype.UUID{Bytes: id, Valid: true}
	}
	var page NotificationPage
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := store.New(tx).ListNotifications(ctx, p)
		if err != nil {
			return fmt.Errorf("app: listing notifications: %w", err)
		}
		if len(rows) > limit {
			rows = rows[:limit]
			last := rows[limit-1]
			page.NextCursor = cursor(last.CreatedAt, last.ID)
		}
		page.Notifications = make([]Notification, len(rows))
		for i, r := range rows {
			n := Notification{ID: r.ID, ApplicationID: r.ApplicationID, ItemID: r.ItemID, Kind: domain.Kind(r.Kind),
				Environment: r.Environment, Network: r.Network, Label: ptr(r.Label), FromState: domain.State(r.FromState),
				ToState: domain.State(r.ToState), Event: r.Event, Reason: ptr(r.Reason), ChangedAt: r.ChangedAt}
			if r.TicketNumber.Valid {
				ref := domain.Reference(r.TicketNumber.Int64)
				n.Reference = &ref
			}
			if r.ReadAt.Valid {
				at := r.ReadAt.Time
				n.ReadAt = &at
			}
			page.Notifications[i] = n
		}
		return nil
	})
	return page, err
}

// MarkNotificationRead marks a notification read for the whole account;
// one already read stays as it was. Needs applications:read.
func (s *Service) MarkNotificationRead(ctx context.Context, c Caller, tenant, id uuid.UUID) error {
	if err := s.authorizeDashboard(ctx, c, tenant, PermRead); err != nil {
		return err
	}
	now := s.Clock.Now().UTC()
	return s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.GetNotification(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("app: reading the notification: %w", err)
		}
		if _, err := q.MarkNotificationRead(ctx, store.MarkNotificationReadParams{At: now, ID: id}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("app: marking the notification read: %w", err)
		}
		return nil
	})
}

// RunNotifications sends the status emails that are due (task 10.6,
// OQ-55), at least once each: found across clients, then each under its
// notification's lock in its client's transaction, sent, and marked sent
// in that transaction. A failure is tried again (domain.NextEmailAttempt)
// and given up, with an alert, a day after it was first due; nobody to
// send it to is skipped. The recipient's address is looked up on each
// send, never stored, and never logged.
func (s *Service) RunNotifications(ctx context.Context) (sent int, err error) {
	now := s.Clock.Now().UTC()
	var due []store.ListDueEmailsRow
	err = s.Pool.WithRoleTx(ctx, systemRole, func(ctx context.Context, tx pgx.Tx) error {
		due, err = store.New(tx).ListDueEmails(ctx, store.ListDueEmailsParams{Now: now, Max: sweepBatch})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("app: finding due emails: %w", err)
	}
	for _, d := range due {
		ok, err := s.sendNotification(ctx, d.TenantID, d.ID, now)
		if err != nil {
			return sent, err
		}
		if ok {
			sent++
		}
	}
	return sent, nil
}

func (s *Service) sendNotification(ctx context.Context, tenant, id uuid.UUID, now time.Time) (bool, error) {
	sent := false
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		n, err := q.LockDueEmail(ctx, store.LockDueEmailParams{ID: id, Now: now})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another sweep has it, or it's done
		}
		if err != nil {
			return fmt.Errorf("app: locking the notification: %w", err)
		}
		to, name, err := s.recipient(ctx, tenant, n.CreatedBy)
		if err != nil {
			return s.emailFailed(ctx, q, tenant, n, now, "the recipient couldn't be looked up")
		}
		if to == "" {
			if err := q.MarkEmailEnded(ctx, store.MarkEmailEndedParams{Status: "skipped", ID: n.ID}); err != nil {
				return fmt.Errorf("app: skipping the email: %w", err)
			}
			return nil
		}
		e := adapters.StatusEmail{Environment: n.Environment, To: to, Name: name, Kind: string(n.Kind), Network: n.Network, FromState: string(n.FromState),
			ToState: string(n.ToState), Link: fmt.Sprintf("%s/applications/app_%s", s.DashboardURL, n.ApplicationID)}
		if n.TicketNumber.Valid {
			e.Reference = domain.Reference(n.TicketNumber.Int64)
		}
		if n.Label.Valid {
			e.Label = n.Label.String
		}
		if n.Reason.Valid {
			e.Reason = n.Reason.String
		}
		if err := s.Mailer.SendStatus(ctx, e); err != nil {
			return s.emailFailed(ctx, q, tenant, n, now, "the email couldn't be sent")
		}
		if err := q.MarkEmailSent(ctx, store.MarkEmailSentParams{At: now, ID: n.ID}); err != nil {
			return fmt.Errorf("app: marking the email sent: %w", err)
		}
		sent = true
		return nil
	})
	return sent, err
}

// recipient is the application's creator's email and name, else the
// account's billing email; "" when there's neither.
func (s *Service) recipient(ctx context.Context, tenant, creator uuid.UUID) (email, name string, err error) {
	u, err := s.Identity.User(ctx, creator)
	switch {
	case err == nil && u.Email != "":
		return u.Email, u.FullName, nil
	case err != nil && !errors.Is(err, adapters.ErrNoUser):
		return "", "", err
	}
	t, err := s.Accounts.DescribeTenant(ctx, tenant)
	if err != nil {
		return "", "", err
	}
	return t.BillingEmail, "", nil
}

// emailFailed records a failed try and when to try again, or gives up
// with an alert. The cause isn't logged: an SMTP reply may carry the
// address.
func (s *Service) emailFailed(ctx context.Context, q *store.Queries, tenant uuid.UUID, n store.LockDueEmailRow, now time.Time, why string) error {
	attempts := int(n.EmailAttempts) + 1
	if next, ok := domain.NextEmailAttempt(n.CreatedAt, attempts, now); ok {
		s.Logger.WarnContext(ctx, "applications: "+why+"; trying again", "tenant_id", tenant, "notification_id", n.ID,
			"attempts", attempts, "next_at", next)
		if err := q.MarkEmailRetry(ctx, store.MarkEmailRetryParams{NextAt: next, ID: n.ID}); err != nil {
			return fmt.Errorf("app: recording the email's retry: %w", err)
		}
		return nil
	}
	s.Logger.ErrorContext(ctx, "applications: "+why+"; given up", "alert", "applications_notification_failed",
		"tenant_id", tenant, "notification_id", n.ID, "attempts", attempts)
	if err := q.MarkEmailEnded(ctx, store.MarkEmailEndedParams{Status: "failed", ID: n.ID}); err != nil {
		return fmt.Errorf("app: recording the email's failure: %w", err)
	}
	return nil
}

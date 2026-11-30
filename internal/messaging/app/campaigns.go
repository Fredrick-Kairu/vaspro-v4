package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/store"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// ErrConflict is a campaign or upload not in a state for the request
// (VAL-4028).
var ErrConflict = errors.New("app: not in a state for this")

// CampaignConfig sets campaigns' runner (task 7.11, OQ-30).
type CampaignConfig struct {
	// MaxPace is the most hand-off batches a minute a campaign may ask
	// for; DefaultPace is a campaign's when it asks for none.
	MaxPace, DefaultPace int
	// PageSize is the recipients read per page, and so the most messages
	// per hand-off batch and hold (500, the engine's batch).
	PageSize int
	// Runners is how many campaigns one replica expands at once; Claim
	// how many due campaigns a pass looks at.
	Runners, Claim int
	// InlineWait is the longest a runner waits for its next batch before
	// giving the campaign back to be picked up again when it's due;
	// negative never waits.
	InlineWait time.Duration
}

// DefaultCampaignConfig is OQ-30's defaults.
func DefaultCampaignConfig() CampaignConfig {
	return CampaignConfig{MaxPace: 600, DefaultPace: 60, PageSize: 500, Runners: 4, Claim: 20, InlineWait: 2 * time.Second}
}

// CampaignRequest is createCampaign's body.
type CampaignRequest struct {
	Name          string
	SenderID      string
	Text          string
	Purpose       domain.Purpose
	Audience      domain.AudienceType
	AudienceID    uuid.UUID
	ScheduledAt   time.Time // zero: now
	OutsideWindow domain.OutsideWindow
	OnShortfall   domain.ShortfallPolicy
	Pace          int // zero: the default
}

// Campaign is a campaign as the API shows it.
type Campaign struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	Name          string
	Environment   string
	Status        string
	Audience      domain.AudienceType
	AudienceID    uuid.UUID
	SenderID      string
	Text          string
	Purpose       domain.Purpose
	Encoding      domain.Encoding
	Segments      int
	OutsideWindow domain.OutsideWindow
	OnShortfall   domain.ShortfallPolicy
	Pace          int
	ScheduledAt   time.Time
	StartedAt     time.Time
	Planned       *int
	NextBatchAt   time.Time
	ExpandedAt    time.Time
	FinishedAt    time.Time
	ReasonCode    string
	Recipients    int
	Accepted      int
	Rejected      int
	Delivered     int
	Failed        int
	Expired       int
	CreatedAt     time.Time
}

func toCampaign(r store.MessagingCampaign) Campaign {
	c := Campaign{
		ID: r.ID, TenantID: r.TenantID, Name: r.Name, Environment: r.Environment, Status: r.Status, Audience: domain.AudienceType(r.AudienceType),
		AudienceID: r.AudienceID, SenderID: r.SenderID, Text: r.Text.String, Purpose: domain.Purpose(r.Purpose),
		Encoding: domain.Encoding(r.Encoding), Segments: int(r.Segments), OutsideWindow: domain.OutsideWindow(r.OutsideWindow),
		OnShortfall: domain.ShortfallPolicy(r.OnShortfall), Pace: int(r.Pace), ScheduledAt: r.ScheduledAt.Time,
		StartedAt: r.StartedAt.Time, NextBatchAt: r.NextBatchAt.Time, ExpandedAt: r.ExpandedAt.Time, FinishedAt: r.FinishedAt.Time,
		ReasonCode: r.ReasonCode.String, Recipients: int(r.Recipients), Accepted: int(r.Accepted), Rejected: int(r.Rejected),
		Delivered: int(r.Delivered), Failed: int(r.Failed), Expired: int(r.Expired), CreatedAt: r.CreatedAt,
	}
	if r.Planned.Valid {
		p := int(r.Planned.Int32)
		c.Planned = &p
	}
	return c
}

// CreateCampaign schedules a campaign (task 7.11): a dashboard user with
// messaging:manage, or a live API client in its own account. Its text and
// sender are checked now; its audience, balance and limits when it
// starts. An upload must be ready and unused, and the campaign takes it.
// A promotional campaign that refuses to wait for the send window can't
// be scheduled outside it.
func (s *Service) CreateCampaign(ctx context.Context, c Caller, tenant uuid.UUID, req CampaignRequest) (Campaign, error) {
	if req.OutsideWindow == "" {
		req.OutsideWindow = domain.OutsideQueue
	}
	if req.OnShortfall == "" {
		req.OnShortfall = domain.ShortfallCancel
	}
	if req.Pace == 0 {
		req.Pace = s.Campaigns.DefaultPace
	}
	spec := domain.CampaignSpec{Name: req.Name, Purpose: req.Purpose, Audience: req.Audience,
		OutsideWindow: req.OutsideWindow, OnShortfall: req.OnShortfall, Pace: req.Pace}
	if err := domain.CheckCampaign(spec, s.Campaigns.MaxPace); err != nil {
		return Campaign{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if req.AudienceID == uuid.Nil {
		return Campaign{}, fmt.Errorf("%w: an audience_id", ErrValidation)
	}
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Campaign{}, err
	}
	acct, err := s.loadAccount(ctx, tenant, c.Env())
	if err != nil {
		return Campaign{}, err
	}
	sender, err := domain.SenderID(req.SenderID, acct.pack.SMS.SenderIDs)
	if err != nil {
		return Campaign{}, refuse(problem.RTE6020, "sender ID %q isn't one VASPRO sends on here", req.SenderID)
	}
	enc, segments, err := domain.Segments(req.Text)
	if err != nil {
		return Campaign{}, refuse(problem.VAL4027, "the text is empty or needs more than 15 segments")
	}
	at := req.ScheduledAt
	if at.Before(acct.now) {
		at = acct.now
	}
	if req.Purpose == domain.Promotional && req.OutsideWindow == domain.OutsideReject {
		if _, inside, err := domain.NextSendTime(acct.window, acct.winZone, at); err != nil {
			return Campaign{}, err
		} else if !inside {
			return Campaign{}, refuse(problem.CMP4030, "outside the country's hours for promotional messages")
		}
	}
	id, err := ids.New()
	if err != nil {
		return Campaign{}, err
	}
	p := store.CreateCampaignParams{
		ID: id, TenantID: tenant, Name: req.Name, Status: "scheduled", AudienceType: string(req.Audience),
		AudienceID: req.AudienceID, SenderID: sender, Text: text(req.Text), Purpose: string(req.Purpose),
		OutsideWindow: string(req.OutsideWindow), OnShortfall: string(req.OnShortfall), Pace: int32(req.Pace), //nolint:gosec // checked against MaxPace
		Encoding: string(enc), Segments: int32(segments), ScheduledAt: timestamp(at), //nolint:gosec // 1–15
		Environment: c.Env(),
	}
	if c.IsClient() {
		p.ApiClientID = uuidOf(c.Client)
	} else {
		p.CreatedBy = uuidOf(c.User)
	}
	var row store.MessagingCampaign
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		if req.Audience == domain.AudienceUpload {
			if err := takeUpload(ctx, q, req.AudienceID); err != nil {
				return err
			}
		}
		var err error
		row, err = q.CreateCampaign(ctx, p)
		return err
	})
	if err != nil {
		return Campaign{}, fmt.Errorf("app: creating the campaign: %w", err)
	}
	return toCampaign(row), nil
}

// takeUpload gives a ready, unused upload to a campaign, which keeps its
// file until it has been expanded.
func takeUpload(ctx context.Context, q *store.Queries, id uuid.UUID) error {
	u, err := q.GetUploadForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if u.Status != "ready" || !u.DeleteAfter.Valid || u.DeletedAt.Valid {
		return fmt.Errorf("%w: the upload is %s, or another campaign has it", ErrConflict, u.Status)
	}
	return q.TakeUpload(ctx, id)
}

// GetCampaign reads one campaign.
func (s *Service) GetCampaign(ctx context.Context, c Caller, tenant, id uuid.UUID) (Campaign, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return Campaign{}, err
	}
	var row store.MessagingCampaign
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetCampaign(ctx, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(row.Environment)) {
		return Campaign{}, ErrNotFound
	}
	if err != nil {
		return Campaign{}, fmt.Errorf("app: reading the campaign: %w", err)
	}
	return toCampaign(row), nil
}

// CampaignPage is a page of campaigns, newest first.
type CampaignPage struct {
	Campaigns []Campaign
	Next      string
}

// ListCampaigns pages an account's campaigns, newest first, optionally
// by status.
func (s *Service) ListCampaigns(ctx context.Context, c Caller, tenant uuid.UUID, status, env, cursor string, limit int) (CampaignPage, error) {
	if err := s.authorize(ctx, c, tenant, PermRead); err != nil {
		return CampaignPage{}, err
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return CampaignPage{}, fmt.Errorf("%w: limit 1 to 100", ErrValidation)
	}
	switch status {
	case "", "scheduled", "expanding", "sending", "completed", "cancelled", "failed":
	default:
		return CampaignPage{}, fmt.Errorf("%w: status %q", ErrValidation, status)
	}
	env, err := envFilter(c, env)
	if err != nil {
		return CampaignPage{}, err
	}
	p := store.ListCampaignsParams{Status: text(status), Environment: text(env), PageSize: int32(limit) + 1} //nolint:gosec // at most 101
	if cursor != "" {
		at, id, err := decodeCursor(cursor)
		if err != nil {
			return CampaignPage{}, err
		}
		p.BeforeCreatedAt, p.BeforeID = pgtype.Timestamptz{Time: at, Valid: true}, uuidOf(id)
	}
	var rows []store.MessagingCampaign
	err = s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListCampaigns(ctx, p)
		return err
	})
	if err != nil {
		return CampaignPage{}, fmt.Errorf("app: listing campaigns: %w", err)
	}
	var out CampaignPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.Next = encodeCursor(last.CreatedAt, last.ID)
	}
	for _, r := range rows {
		out.Campaigns = append(out.Campaigns, toCampaign(r))
	}
	return out, nil
}

// CancelCampaign stops a campaign that hasn't finished expanding: nothing
// more is expanded, and what's already handed off carries on. Its upload's
// file goes 2 days on. Once it's sending or final it's VAL-4028.
func (s *Service) CancelCampaign(ctx context.Context, c Caller, tenant, id uuid.UUID) (Campaign, error) {
	if err := s.authorize(ctx, c, tenant, PermManage); err != nil {
		return Campaign{}, err
	}
	now := s.Clock.Now()
	var row store.MessagingCampaign
	err := s.Pool.WithTenantTx(ctx, tenant, func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		cur, err := q.GetCampaignForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.sees(cur.Environment)) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.Status != "scheduled" && cur.Status != "expanding" {
			return fmt.Errorf("%w: the campaign is %s", ErrConflict, cur.Status)
		}
		if err := q.CancelCampaign(ctx, store.CancelCampaignParams{ID: id, At: now}); err != nil {
			return err
		}
		if err := s.releaseUpload(ctx, q, cur, now); err != nil {
			return err
		}
		row, err = q.GetCampaign(ctx, id)
		return err
	})
	if err != nil {
		return Campaign{}, fmt.Errorf("app: cancelling the campaign: %w", err)
	}
	return toCampaign(row), nil
}

// releaseUpload starts an upload campaign's file's 2 days (§8) once it no
// longer needs it.
func (s *Service) releaseUpload(ctx context.Context, q *store.Queries, c store.MessagingCampaign, now time.Time) error {
	if c.AudienceType != string(domain.AudienceUpload) {
		return nil
	}
	return q.ReleaseUpload(ctx, store.ReleaseUploadParams{ID: c.AudienceID, DeleteAfter: now.Add(s.uploadRetention())})
}

// envFilter is the environment a listing shows: an API client's own, or
// a dashboard user's choice ("" for both).
func envFilter(c Caller, asked string) (string, error) {
	switch {
	case c.IsClient():
		return c.Env(), nil
	case asked == "" || asked == EnvLive || asked == EnvSandbox:
		return asked, nil
	}
	return "", fmt.Errorf("%w: environment %q", ErrValidation, asked)
}

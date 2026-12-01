package api

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Campaigns and their recipient uploads (task 7.11).

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func toAPICampaign(c app.Campaign) Campaign {
	env := CampaignEnvironment(c.Environment)
	return Campaign{
		Environment: &env,
		Id:          c.ID.String(), Name: c.Name, Status: CampaignStatus(c.Status),
		Audience: Audience{Type: AudienceType(c.Audience), Id: c.AudienceID}, SenderId: c.SenderID, Text: str(c.Text),
		Purpose: Purpose(c.Purpose), Encoding: CampaignEncoding(c.Encoding), Segments: c.Segments,
		OutsideWindow: OutsideWindow(c.OutsideWindow), OnShortfall: CampaignOnShortfall(c.OnShortfall), Pace: c.Pace,
		ScheduledAt: timePtr(c.ScheduledAt), StartedAt: timePtr(c.StartedAt), Planned: c.Planned,
		NextBatchAt: timePtr(c.NextBatchAt), ExpandedAt: timePtr(c.ExpandedAt), FinishedAt: timePtr(c.FinishedAt),
		ReasonCode: str(c.ReasonCode), Recipients: c.Recipients, Accepted: c.Accepted, Rejected: c.Rejected,
		Delivered: c.Delivered, Failed: c.Failed, Expired: c.Expired, CreatedAt: c.CreatedAt,
	}
}

func toAPIUpload(u app.Upload) Upload {
	out := Upload{
		Id: u.ID.String(), Status: UploadStatus(u.Status), FileName: u.FileName, ContentType: u.ContentType,
		RowsValid: u.RowsValid, RowsInvalid: u.RowsInvalid, ReasonCode: str(u.ReasonCode),
		UploadExpiresAt: u.ExpiresAt, DeleteAfter: timePtr(u.DeleteAfter), Deleted: u.Deleted, CreatedAt: u.CreatedAt,
	}
	if u.SizeBytes > 0 {
		out.SizeBytes = &u.SizeBytes
	}
	return out
}

func idOf(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, problem.New(problem.VAL4003, "no such "+what)
	}
	return id, nil
}

// CreateCampaign implements StrictServerInterface.
func (h *Handlers) CreateCampaign(ctx context.Context, req CreateCampaignRequestObject) (CreateCampaignResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	b := req.Body
	in := app.CampaignRequest{
		Name: b.Name, SenderID: b.SenderId, Text: b.Text, Purpose: domain.Purpose(b.Purpose),
		Audience: domain.AudienceType(b.Audience.Type), AudienceID: b.Audience.Id, OutsideWindow: outside(b.OutsideWindow),
	}
	if b.ScheduledAt != nil {
		in.ScheduledAt = *b.ScheduledAt
	}
	if b.OnShortfall != nil {
		in.OnShortfall = domain.ShortfallPolicy(*b.OnShortfall)
	}
	if b.Pace != nil {
		if *b.Pace < 1 {
			return nil, problem.New(problem.VAL4000, "pace is 1 or more batches a minute")
		}
		in.Pace = *b.Pace
	}
	c, err := h.app.CreateCampaign(ctx, callerFromContext(ctx), tenant, in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateCampaign201JSONResponse(toAPICampaign(c)), nil
}

// GetCampaign implements StrictServerInterface.
func (h *Handlers) GetCampaign(ctx context.Context, req GetCampaignRequestObject) (GetCampaignResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := idOf(req.CampaignId, "campaign")
	if err != nil {
		return nil, err
	}
	c, err := h.app.GetCampaign(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetCampaign200JSONResponse(toAPICampaign(c)), nil
}

// ListCampaigns implements StrictServerInterface.
func (h *Handlers) ListCampaigns(ctx context.Context, req ListCampaignsRequestObject) (ListCampaignsResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	p := req.Params
	status, env, limit := "", "", 0
	if p.Status != nil {
		status = string(*p.Status)
	}
	if p.Environment != nil {
		env = string(*p.Environment)
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	page, err := h.app.ListCampaigns(ctx, callerFromContext(ctx), tenant, status, env, deref(p.Cursor), limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListCampaigns200JSONResponse{Campaigns: []Campaign{}, NextCursor: str(page.Next)}
	for _, c := range page.Campaigns {
		out.Campaigns = append(out.Campaigns, toAPICampaign(c))
	}
	return out, nil
}

// CancelCampaign implements StrictServerInterface.
func (h *Handlers) CancelCampaign(ctx context.Context, req CancelCampaignRequestObject) (CancelCampaignResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := idOf(req.CampaignId, "campaign")
	if err != nil {
		return nil, err
	}
	c, err := h.app.CancelCampaign(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return CancelCampaign200JSONResponse(toAPICampaign(c)), nil
}

// CreateRecipientUpload implements StrictServerInterface.
func (h *Handlers) CreateRecipientUpload(ctx context.Context, req CreateRecipientUploadRequestObject) (CreateRecipientUploadResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	t, err := h.app.CreateUpload(ctx, callerFromContext(ctx), tenant, req.Body.FileName, string(req.Body.ContentType))
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateRecipientUpload201JSONResponse{Upload: toAPIUpload(t.Upload), Url: t.URL, Fields: t.Fields, MaxBytes: t.MaxBytes}, nil
}

// GetRecipientUpload implements StrictServerInterface.
func (h *Handlers) GetRecipientUpload(ctx context.Context, req GetRecipientUploadRequestObject) (GetRecipientUploadResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := idOf(req.UploadId, "upload")
	if err != nil {
		return nil, err
	}
	u, err := h.app.GetUpload(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetRecipientUpload200JSONResponse(toAPIUpload(u)), nil
}

// ConfirmRecipientUpload implements StrictServerInterface.
func (h *Handlers) ConfirmRecipientUpload(ctx context.Context, req ConfirmRecipientUploadRequestObject) (ConfirmRecipientUploadResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := idOf(req.UploadId, "upload")
	if err != nil {
		return nil, err
	}
	u, err := h.app.ConfirmUpload(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return ConfirmRecipientUpload202JSONResponse(toAPIUpload(u)), nil
}

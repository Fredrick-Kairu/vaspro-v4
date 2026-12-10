package api

import (
	"context"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
)

// ListApplicationNotifications is the dashboard's list (task 10.6).
func (h *Handlers) ListApplicationNotifications(ctx context.Context, req ListApplicationNotificationsRequestObject) (ListApplicationNotificationsResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	f := app.NotificationFilter{}
	if req.Params.Unread != nil {
		f.Unread = *req.Params.Unread
	}
	if req.Params.Environment != nil {
		f.Environment = string(*req.Params.Environment)
	}
	if req.Params.Cursor != nil {
		f.Cursor = *req.Params.Cursor
	}
	if req.Params.Limit != nil {
		f.Limit = *req.Params.Limit
	}
	page, err := h.app.ListNotifications(ctx, callerFromContext(ctx), tenant, f)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListApplicationNotifications200JSONResponse{Notifications: []ApplicationNotification{}}
	for _, n := range page.Notifications {
		out.Notifications = append(out.Notifications, ApplicationNotification{
			Id: n.ID, ApplicationId: applicationPrefix + "_" + n.ApplicationID.String(), ItemId: itemPrefix + "_" + n.ItemID.String(),
			Reference: n.Reference, Kind: Kind(n.Kind), Environment: Environment(n.Environment), Network: n.Network, Label: n.Label,
			FromState: State(n.FromState), ToState: State(n.ToState), Event: n.Event, Reason: n.Reason, ChangedAt: n.ChangedAt, ReadAt: n.ReadAt,
		})
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	return out, nil
}

// MarkApplicationNotificationRead marks one read for the account.
func (h *Handlers) MarkApplicationNotificationRead(ctx context.Context, req MarkApplicationNotificationReadRequestObject) (MarkApplicationNotificationReadResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	if err := h.app.MarkNotificationRead(ctx, callerFromContext(ctx), tenant, req.NotificationId); err != nil {
		return nil, toProblem(err)
	}
	return MarkApplicationNotificationRead204Response{}, nil
}

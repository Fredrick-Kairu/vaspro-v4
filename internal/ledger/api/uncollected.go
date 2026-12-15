package api

import (
	"context"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/ledger/app"
)

// Finance's uncollected charges (task 11.7): the queue and the
// write-off's maker-checker steps.

func (h *Handlers) ListUncollectedCharges(ctx context.Context, request ListUncollectedChargesRequestObject) (ListUncollectedChargesResponseObject, error) {
	params := request.Params
	var f app.UncollectedFilter
	if params.TenantId != nil {
		tenant, err := uuid.Parse(*params.TenantId)
		if err != nil {
			return nil, problem.New(problem.VAL4000, "tenant_id must be a UUID")
		}
		f.TenantID = &tenant
	}
	if params.Status != nil {
		f.Status = string(*params.Status)
	}
	if params.Cursor != nil {
		f.Cursor = *params.Cursor
	}
	if params.Limit != nil {
		f.Limit = *params.Limit
	}
	page, err := h.app.ListUncollected(ctx, callerFromContext(ctx), f)
	if err != nil {
		return nil, toProblem(err)
	}
	resp := ListUncollectedCharges200JSONResponse{Charges: make([]UncollectedCharge, len(page.Charges))}
	for i, c := range page.Charges {
		resp.Charges[i] = chargeResponse(c)
	}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	return resp, nil
}

func (h *Handlers) RequestWriteOff(ctx context.Context, request RequestWriteOffRequestObject) (RequestWriteOffResponseObject, error) {
	c, err := h.app.RequestWriteOff(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.ChargeId), request.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return RequestWriteOff200JSONResponse(chargeResponse(c)), nil
}

func (h *Handlers) ApproveWriteOff(ctx context.Context, request ApproveWriteOffRequestObject) (ApproveWriteOffResponseObject, error) {
	c, err := h.app.ApproveWriteOff(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.ChargeId))
	if err != nil {
		return nil, toProblem(err)
	}
	return ApproveWriteOff200JSONResponse(chargeResponse(c)), nil
}

func (h *Handlers) RejectWriteOff(ctx context.Context, request RejectWriteOffRequestObject) (RejectWriteOffResponseObject, error) {
	c, err := h.app.RejectWriteOff(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.ChargeId), request.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return RejectWriteOff200JSONResponse(chargeResponse(c)), nil
}

func chargeResponse(c app.UncollectedCharge) UncollectedCharge {
	out := UncollectedCharge{
		Id: c.ID.String(), TenantId: c.TenantID.String(), AccountId: c.AccountID.String(), HoldId: c.HoldID.String(),
		Tokens: c.Tokens.String(), Events: c.Events, Status: UncollectedChargeStatus(c.Status), CreatedAt: c.CreatedAt,
		CollectedAt: c.CollectedAt, RequestedBy: idString(c.RequestedBy), RequestReason: nonEmpty(c.RequestReason),
		DecidedBy: idString(c.DecidedBy), DecidedAt: c.DecidedAt,
	}
	if c.Changes != nil {
		changes := make([]UncollectedChange, len(c.Changes))
		for i, ch := range c.Changes {
			changes[i] = UncollectedChange{
				Change: UncollectedChangeChange(ch.Change), From: nonEmpty(ch.From), To: ch.To,
				Actor: idString(ch.Actor), Reason: nonEmpty(ch.Reason), At: ch.At,
			}
		}
		out.Changes = &changes
	}
	return out
}

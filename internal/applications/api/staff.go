package api

import (
	"bytes"
	"context"
	"io"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// staffFrom is the dashboard user the gateway forwarded, as staff; an
// API client is never staff, so it's refused (AUTH-4025).
func staffFrom(ctx context.Context) app.Staff {
	c := callerFromContext(ctx)
	if c.IsClient() {
		return app.Staff{}
	}
	return app.Staff{User: c.User, Session: c.Session}
}

func appID(raw string) (uuid.UUID, error) { return applicationOf(raw) }

func (h *Handlers) ChooseApplicationOption(ctx context.Context, req ChooseApplicationOptionRequestObject) (ChooseApplicationOptionResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	a, err := h.app.ChooseOption(ctx, callerFromContext(ctx), tenant, id, req.Network, req.Body.OptionId)
	if err != nil {
		return nil, toProblem(err)
	}
	return ChooseApplicationOption200JSONResponse(toAPI(a)), nil
}

func (h *Handlers) RequestMoreApplicationOptions(ctx context.Context, req RequestMoreApplicationOptionsRequestObject) (RequestMoreApplicationOptionsResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	a, err := h.app.RequestMoreOptions(ctx, callerFromContext(ctx), tenant, id, req.Network)
	if err != nil {
		return nil, toProblem(err)
	}
	return RequestMoreApplicationOptions200JSONResponse(toAPI(a)), nil
}

func (h *Handlers) ListApplicationQueue(ctx context.Context, req ListApplicationQueueRequestObject) (ListApplicationQueueResponseObject, error) {
	f := app.QueueFilter{Assignee: req.Params.Assignee, Tenant: req.Params.TenantId}
	if req.Params.Reference != nil {
		f.Reference = *req.Params.Reference
	}
	if req.Params.Kind != nil {
		f.Kind = domain.Kind(*req.Params.Kind)
	}
	if req.Params.Network != nil {
		f.Network = *req.Params.Network
	}
	if req.Params.State != nil {
		f.State = domain.State(*req.Params.State)
	}
	if req.Params.Cursor != nil {
		f.Cursor = *req.Params.Cursor
	}
	if req.Params.Limit != nil {
		f.Limit = *req.Params.Limit
	}
	page, err := h.app.Queue(ctx, staffFrom(ctx), f)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListApplicationQueue200JSONResponse{Tickets: []Ticket{}}
	for _, t := range page.Tickets {
		out.Tickets = append(out.Tickets, toAPITicket(t))
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	return out, nil
}

func (h *Handlers) GetApplicationTicket(ctx context.Context, req GetApplicationTicketRequestObject) (GetApplicationTicketResponseObject, error) {
	id, err := appID(req.ApplicationId)
	if err != nil {
		return nil, err
	}
	t, err := h.app.Ticket(ctx, staffFrom(ctx), id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetApplicationTicket200JSONResponse(toAPITicket(t)), nil
}

func (h *Handlers) AssignApplicationTicket(ctx context.Context, req AssignApplicationTicketRequestObject) (AssignApplicationTicketResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Assign(ctx, st, id, req.Body.AssigneeId)
	})
	if err != nil {
		return nil, err
	}
	return AssignApplicationTicket200JSONResponse(t), nil
}

func (h *Handlers) AddApplicationTicketNote(ctx context.Context, req AddApplicationTicketNoteRequestObject) (AddApplicationTicketNoteResponseObject, error) {
	in := app.NoteInput{Body: req.Body.Body}
	if req.Body.Network != nil {
		in.Network = *req.Body.Network
	}
	if req.Body.VisibleToClient != nil {
		in.VisibleToClient = *req.Body.VisibleToClient
	}
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.AddNote(ctx, st, id, in)
	})
	if err != nil {
		return nil, err
	}
	return AddApplicationTicketNote200JSONResponse(t), nil
}

func (h *Handlers) StartApplicationSourcing(ctx context.Context, req StartApplicationSourcingRequestObject) (StartApplicationSourcingResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.StartSourcing(ctx, st, id, req.Network)
	})
	if err != nil {
		return nil, err
	}
	return StartApplicationSourcing200JSONResponse(t), nil
}

func (h *Handlers) OfferApplicationOptions(ctx context.Context, req OfferApplicationOptionsRequestObject) (OfferApplicationOptionsResponseObject, error) {
	opts := make([]app.OptionInput, len(req.Body.Options))
	for i, o := range req.Body.Options {
		opts[i] = optionInput(o)
	}
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.OfferOptions(ctx, st, id, req.Network, opts)
	})
	if err != nil {
		return nil, err
	}
	return OfferApplicationOptions200JSONResponse(t), nil
}

func (h *Handlers) StartApplicationApplying(ctx context.Context, req StartApplicationApplyingRequestObject) (StartApplicationApplyingResponseObject, error) {
	opt := optionInput(*req.Body)
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.StartApplying(ctx, st, id, req.Network, opt)
	})
	if err != nil {
		return nil, err
	}
	return StartApplicationApplying200JSONResponse(t), nil
}

func (h *Handlers) SetApplicationMnoReference(ctx context.Context, req SetApplicationMnoReferenceRequestObject) (SetApplicationMnoReferenceResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.SetMNOReference(ctx, st, id, req.Network, req.Body.MnoReference)
	})
	if err != nil {
		return nil, err
	}
	return SetApplicationMnoReference200JSONResponse(t), nil
}

func (h *Handlers) ApproveApplicationNetwork(ctx context.Context, req ApproveApplicationNetworkRequestObject) (ApproveApplicationNetworkResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Approve(ctx, st, id, req.Network)
	})
	if err != nil {
		return nil, err
	}
	return ApproveApplicationNetwork200JSONResponse(t), nil
}

func (h *Handlers) RejectApplicationNetwork(ctx context.Context, req RejectApplicationNetworkRequestObject) (RejectApplicationNetworkResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Reject(ctx, st, id, req.Network, req.Body.Reason)
	})
	if err != nil {
		return nil, err
	}
	return RejectApplicationNetwork200JSONResponse(t), nil
}

// staffTicket runs a staff use case on the path's application and
// answers its ticket.
func staffTicket(ctx context.Context, rawID string, fn func(app.Staff, uuid.UUID) (app.Ticket, error)) (Ticket, error) {
	id, err := appID(rawID)
	if err != nil {
		return Ticket{}, err
	}
	t, err := fn(staffFrom(ctx), id)
	if err != nil {
		return Ticket{}, toProblem(err)
	}
	return toAPITicket(t), nil
}

func optionInput(o OptionInput) app.OptionInput {
	return app.OptionInput{Code: o.Code, SetupFeeMinor: o.SetupFeeMinor, RecurringFeeMinor: o.RecurringFeeMinor,
		Interval: string(o.Interval), PricesIncludeTax: o.PricesIncludeTax, HeldUntil: o.HeldUntil}
}

func toAPITicket(t app.Ticket) Ticket {
	out := Ticket{Id: t.ID, Reference: t.Reference, TenantId: t.Application.TenantID, AssigneeId: t.AssigneeID,
		OpenedAt: t.OpenedAt, ClosedAt: t.ClosedAt, Application: toAPI(t.Application),
		Notes: []TicketNote{}, History: []TicketChange{}, Timers: []TicketTimer{}, Expiries: []TicketExpiry{}, Checklist: []ChecklistLine{}}
	for _, c := range t.Checklist {
		out.Checklist = append(out.Checklist, ChecklistLine{DocumentType: c.DocumentType, Verified: c.Verified, Note: c.Note,
			CheckedBy: c.CheckedBy, CheckedAt: c.CheckedAt})
	}
	for _, e := range t.Expiries {
		out.Expiries = append(out.Expiries, TicketExpiry{Network: e.Network, OperatorExpiresOn: openapi_types.Date{Time: e.ExpiresOn}, RenewalNotifiedAt: e.RenewalNotifiedAt})
	}
	for _, n := range t.Notes {
		out.Notes = append(out.Notes, TicketNote{Network: n.Network, AuthorId: n.AuthorID, Body: n.Body,
			VisibleToClient: n.VisibleToClient, CreatedAt: n.CreatedAt})
	}
	for _, c := range t.History {
		out.History = append(out.History, TicketChange{Network: c.Network, FromState: State(c.From), ToState: State(c.To),
			Event: c.Event, Actor: TicketChangeActor(c.Actor), ActorId: c.ActorID, Reason: c.Reason, At: c.At})
	}
	for _, tm := range t.Timers {
		out.Timers = append(out.Timers, TicketTimer{Network: tm.Network, Phase: TicketTimerPhase(tm.Phase), StartedAt: tm.StartedAt,
			WarnAt: tm.WarnAt, BreachAt: tm.BreachAt, WarnedAt: tm.WarnedAt, BreachedAt: tm.BreachedAt, StoppedAt: tm.StoppedAt})
	}
	return out
}

// --- task 10.7a: suspension, expiry, renewals and bulk updates ---

func (h *Handlers) SuspendApplicationNetwork(ctx context.Context, req SuspendApplicationNetworkRequestObject) (SuspendApplicationNetworkResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Suspend(ctx, st, id, req.Network, req.Body.Reason)
	})
	if err != nil {
		return nil, err
	}
	return SuspendApplicationNetwork200JSONResponse(t), nil
}

func (h *Handlers) ReactivateApplicationNetwork(ctx context.Context, req ReactivateApplicationNetworkRequestObject) (ReactivateApplicationNetworkResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Reactivate(ctx, st, id, req.Network)
	})
	if err != nil {
		return nil, err
	}
	return ReactivateApplicationNetwork200JSONResponse(t), nil
}

func (h *Handlers) ExpireApplicationNetwork(ctx context.Context, req ExpireApplicationNetworkRequestObject) (ExpireApplicationNetworkResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.Expire(ctx, st, id, req.Network, req.Body.Reason)
	})
	if err != nil {
		return nil, err
	}
	return ExpireApplicationNetwork200JSONResponse(t), nil
}

func (h *Handlers) SetApplicationOperatorExpiry(ctx context.Context, req SetApplicationOperatorExpiryRequestObject) (SetApplicationOperatorExpiryResponseObject, error) {
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.SetOperatorExpiry(ctx, st, id, req.Network, req.Body.ExpiresOn.Time)
	})
	if err != nil {
		return nil, err
	}
	return SetApplicationOperatorExpiry200JSONResponse(t), nil
}

func (h *Handlers) ListApplicationRenewals(ctx context.Context, req ListApplicationRenewalsRequestObject) (ListApplicationRenewalsResponseObject, error) {
	cur, limit := "", 0
	if req.Params.Cursor != nil {
		cur = *req.Params.Cursor
	}
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	page, err := h.app.Renewals(ctx, staffFrom(ctx), cur, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListApplicationRenewals200JSONResponse{Renewals: []Renewal{}}
	for _, r := range page.Renewals {
		out.Renewals = append(out.Renewals, Renewal{ApplicationId: applicationPrefix + "_" + r.ApplicationID.String(), Reference: r.Reference,
			TenantId: r.TenantID, Kind: Kind(r.Kind), Network: r.Network, Label: r.Label, State: State(r.State),
			OperatorExpiresOn: openapi_types.Date{Time: r.ExpiresOn}, RenewalDueAt: r.DueAt})
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	return out, nil
}

func (h *Handlers) BulkUpdateApplicationNetworks(ctx context.Context, req BulkUpdateApplicationNetworksRequestObject) (BulkUpdateApplicationNetworksResponseObject, error) {
	in := app.BulkRequest{Action: string(req.Body.Action)}
	if req.Body.Reason != nil {
		in.Reason = *req.Body.Reason
	}
	for _, it := range req.Body.Items {
		id, err := appID(it.ApplicationId)
		if err != nil {
			return nil, err
		}
		item := app.BulkItem{Application: id, Network: it.Network}
		if it.MnoReference != nil {
			item.MNOReference = *it.MnoReference
		}
		if it.Option != nil {
			opt := optionInput(*it.Option)
			item.Option = &opt
		}
		in.Items = append(in.Items, item)
	}
	res, err := h.app.Bulk(ctx, staffFrom(ctx), in)
	if err != nil {
		return nil, toProblem(err)
	}
	out := BulkUpdateApplicationNetworks200JSONResponse{Items: []BulkUpdatedItem{}}
	for _, r := range res {
		out.Items = append(out.Items, BulkUpdatedItem{ApplicationId: applicationPrefix + "_" + r.Application.String(),
			Reference: r.Reference, Network: r.Network, State: State(r.State)})
	}
	return out, nil
}

// --- task 10.7b: the checklist and operator batches ---

func (h *Handlers) SetApplicationChecklistLine(ctx context.Context, req SetApplicationChecklistLineRequestObject) (SetApplicationChecklistLineResponseObject, error) {
	note := ""
	if req.Body.Note != nil {
		note = *req.Body.Note
	}
	t, err := staffTicket(ctx, req.ApplicationId, func(st app.Staff, id uuid.UUID) (app.Ticket, error) {
		return h.app.SetCheck(ctx, st, id, req.DocumentType, req.Body.Verified, note)
	})
	if err != nil {
		return nil, err
	}
	return SetApplicationChecklistLine200JSONResponse(t), nil
}

func toAPIBatch(b app.Batch) OperatorBatch {
	return OperatorBatch{Id: b.ID, Network: b.Network, Kind: Kind(b.Kind), CreatedBy: b.CreatedBy, CreatedAt: b.CreatedAt,
		ResultsAppliedAt: b.ResultsAppliedAt, Items: b.Items}
}

func (h *Handlers) CreateOperatorBatch(ctx context.Context, req CreateOperatorBatchRequestObject) (CreateOperatorBatchResponseObject, error) {
	b, err := h.app.CreateBatch(ctx, staffFrom(ctx), req.Body.Network, string(req.Body.Kind))
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateOperatorBatch201JSONResponse(toAPIBatch(b)), nil
}

func (h *Handlers) ListOperatorBatches(ctx context.Context, req ListOperatorBatchesRequestObject) (ListOperatorBatchesResponseObject, error) {
	cur, limit := "", 0
	if req.Params.Cursor != nil {
		cur = *req.Params.Cursor
	}
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	page, err := h.app.Batches(ctx, staffFrom(ctx), cur, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListOperatorBatches200JSONResponse{Batches: []OperatorBatch{}}
	for _, b := range page.Batches {
		out.Batches = append(out.Batches, toAPIBatch(b))
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	return out, nil
}

func (h *Handlers) GetOperatorBatchFiling(ctx context.Context, req GetOperatorBatchFilingRequestObject) (GetOperatorBatchFilingResponseObject, error) {
	b, err := h.app.BatchFiling(ctx, staffFrom(ctx), req.BatchId)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetOperatorBatchFiling200TextcsvResponse{Body: bytes.NewReader(b), ContentLength: int64(len(b))}, nil
}

// maxResultsFile bounds the operator's results file (500 rows fit well).
const maxResultsFile = 512 << 10

func (h *Handlers) ApplyOperatorBatchResults(ctx context.Context, req ApplyOperatorBatchResultsRequestObject) (ApplyOperatorBatchResultsResponseObject, error) {
	file, err := io.ReadAll(io.LimitReader(req.Body, maxResultsFile+1))
	if err != nil {
		return nil, toProblem(err)
	}
	if len(file) > maxResultsFile {
		return nil, toProblem(problem.New(problem.VAL4000, "the results file is over 512 KB"))
	}
	res, err := h.app.ApplyBatchResults(ctx, staffFrom(ctx), req.BatchId, file)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ApplyOperatorBatchResults200JSONResponse{Items: []BulkUpdatedItem{}}
	for _, r := range res {
		out.Items = append(out.Items, BulkUpdatedItem{ApplicationId: applicationPrefix + "_" + r.Application.String(),
			Reference: r.Reference, Network: r.Network, State: State(r.State)})
	}
	return out, nil
}

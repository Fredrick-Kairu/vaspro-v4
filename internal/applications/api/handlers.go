package api

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/applications/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Public ID prefixes: an application and one of its networks.
const (
	applicationPrefix = "app"
	itemPrefix        = "apn"
)

// Handlers implements StrictServerInterface over app.Service.
type Handlers struct{ app *app.Service }

// NewHandlers builds Handlers.
func NewHandlers(a *app.Service) *Handlers { return &Handlers{app: a} }

var _ StrictServerInterface = (*Handlers)(nil)

// toProblem maps the app's errors to the catalogue; a *problem.Problem
// (a refusal the client is told) passes through.
func toProblem(err error) error {
	switch {
	case errors.Is(err, app.ErrNotFound):
		return problem.New(problem.VAL4003, "not found")
	case errors.Is(err, app.ErrPermissionDenied):
		return problem.New(problem.AUTH4024, "your role doesn't allow this")
	case errors.Is(err, app.ErrStaffOnly):
		return problem.New(problem.AUTH4025, "only VASPRO staff may do this")
	case errors.Is(err, app.ErrStepUpRequired):
		return problem.New(problem.AUTH4012, "confirm it's you again (step-up) to do this")
	}
	return err
}

// tenantOf reads the path's account; a malformed one is as unknown.
func tenantOf(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, problem.New(problem.VAL4003, "not found")
	}
	return id, nil
}

func applicationOf(raw string) (uuid.UUID, error) {
	id, err := ids.ParsePrefixed(applicationPrefix, raw)
	if err != nil {
		return uuid.Nil, problem.New(problem.VAL4003, "not found")
	}
	return id, nil
}

func (h *Handlers) GetApplicationForm(ctx context.Context, req GetApplicationFormRequestObject) (GetApplicationFormResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	f, err := h.app.Form(ctx, callerFromContext(ctx), tenant, domain.Kind(req.Kind))
	if err != nil {
		return nil, toProblem(err)
	}
	return GetApplicationForm200JSONResponse{Kind: Kind(f.Kind), CountryCode: f.CountryCode, Networks: f.Form.Networks,
		RequiredDocuments: nonNil(f.Form.RequiredDocuments), PaymentWindowDays: f.PaymentWindowDays}, nil
}

func (h *Handlers) CreateApplication(ctx context.Context, req CreateApplicationRequestObject) (CreateApplicationResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	b := req.Body
	in := app.NewApplication{}
	in.Kind, in.Networks, in.Name, in.Preference, in.Purpose = domain.Kind(b.Kind), b.Networks, b.Name, b.Preference, b.Purpose
	if b.DocumentIds != nil {
		in.DocumentIDs = *b.DocumentIds
	}
	if b.Environment != nil {
		in.Environment = string(*b.Environment)
	}
	a, err := h.app.Create(ctx, callerFromContext(ctx), tenant, in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateApplication201JSONResponse(toAPI(a)), nil
}

func (h *Handlers) ListApplications(ctx context.Context, req ListApplicationsRequestObject) (ListApplicationsResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	f := app.ListFilter{}
	if req.Params.Kind != nil {
		f.Kind = domain.Kind(*req.Params.Kind)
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
	page, err := h.app.List(ctx, callerFromContext(ctx), tenant, f)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListApplications200JSONResponse{Applications: []Application{}}
	for _, a := range page.Applications {
		out.Applications = append(out.Applications, toAPI(a))
	}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	return out, nil
}

func (h *Handlers) GetApplication(ctx context.Context, req GetApplicationRequestObject) (GetApplicationResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	a, err := h.app.Get(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetApplication200JSONResponse(toAPI(a)), nil
}

func (h *Handlers) UpdateApplication(ctx context.Context, req UpdateApplicationRequestObject) (UpdateApplicationResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	p := app.Patch{Name: req.Body.Name, Preference: req.Body.Preference, Purpose: req.Body.Purpose}
	if req.Body.DocumentIds != nil {
		docs := *req.Body.DocumentIds
		p.DocumentIDs = &docs
	}
	a, err := h.app.Update(ctx, callerFromContext(ctx), tenant, id, p)
	if err != nil {
		return nil, toProblem(err)
	}
	return UpdateApplication200JSONResponse(toAPI(a)), nil
}

func (h *Handlers) SubmitApplication(ctx context.Context, req SubmitApplicationRequestObject) (SubmitApplicationResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	a, err := h.app.Submit(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return SubmitApplication200JSONResponse(toAPI(a)), nil
}

func (h *Handlers) WithdrawApplication(ctx context.Context, req WithdrawApplicationRequestObject) (WithdrawApplicationResponseObject, error) {
	tenant, id, err := pathIDs(req.TenantId, req.ApplicationId)
	if err != nil {
		return nil, err
	}
	var networks []string
	reason := ""
	if req.Body != nil {
		if req.Body.Networks != nil {
			networks = *req.Body.Networks
		}
		if req.Body.Reason != nil {
			reason = *req.Body.Reason
		}
	}
	a, err := h.app.Withdraw(ctx, callerFromContext(ctx), tenant, id, networks, reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return WithdrawApplication200JSONResponse(toAPI(a)), nil
}

func pathIDs(tenantRaw, idRaw string) (uuid.UUID, uuid.UUID, error) {
	tenant, err := tenantOf(tenantRaw)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	id, err := applicationOf(idRaw)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return tenant, id, nil
}

func toAPI(a app.Application) Application {
	out := Application{
		Id: applicationPrefix + "_" + a.ID.String(), Kind: Kind(a.Kind), Environment: Environment(a.Environment),
		CountryCode: a.CountryCode, Currency: a.Currency, Name: a.Name, Preference: a.Preference, Purpose: a.Purpose,
		DocumentIds: a.DocumentIDs, Reference: a.Reference, CreatedAt: a.CreatedAt, SubmittedAt: a.SubmittedAt,
		Status: Summary{State: State(a.Status.State), Partly: a.Status.Partly}, Items: []Item{},
	}
	for _, it := range a.Items {
		item := Item{Id: itemPrefix + "_" + it.ID.String(), Network: it.Network, State: State(it.State),
			Label: it.Label, Reason: it.Reason, MnoReference: it.MNOReference, StateChangedAt: it.StateChangedAt, Options: []Option{}}
		for _, o := range it.Options {
			item.Options = append(item.Options, Option{Id: o.ID, Round: o.Round, Code: o.Code, Currency: o.Currency,
				SetupFeeMinor: o.SetupFeeMinor, RecurringFeeMinor: o.RecurringFeeMinor, Interval: OptionInterval(o.Interval),
				PricesIncludeTax: o.PricesIncludeTax, HeldUntil: o.HeldUntil, Status: OptionStatus(o.Status)})
		}
		out.Items = append(out.Items, item)
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

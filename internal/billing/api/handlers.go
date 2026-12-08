package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Handlers implements the generated StrictServerInterface over app.
type Handlers struct{ app *app.Service }

// NewHandlers builds the handlers.
func NewHandlers(a *app.Service) *Handlers { return &Handlers{app: a} }

var _ StrictServerInterface = (*Handlers)(nil)

// toProblem maps the app's errors to the catalogue's codes; anything
// else is SYS-9000 (respondProblem).
func toProblem(err error) error {
	switch {
	case errors.Is(err, app.ErrNotStaff):
		return problem.New(problem.AUTH4025, "only VASPRO staff can do this")
	case errors.Is(err, app.ErrStepUpRequired):
		return problem.New(problem.AUTH4012, "verify again (step-up) first")
	case errors.Is(err, app.ErrPermissionDenied):
		return problem.New(problem.AUTH4024, "your role in this account doesn't allow this")
	case errors.Is(err, app.ErrNotFound):
		return problem.New(problem.VAL4003, "not found")
	case errors.Is(err, app.ErrTopupMaximum):
		return problem.New(problem.PAY6509, err.Error())
	case errors.Is(err, app.ErrValidation):
		return problem.New(problem.VAL4000, err.Error())
	case errors.Is(err, app.ErrMakerCannotDecide):
		return problem.New(problem.VAL4013, "another staff member must decide what you entered")
	case errors.Is(err, app.ErrInsufficientBalance):
		return problem.New(problem.BAL4001, "the main wallet can't pay all the invoice owes; top up first")
	case errors.Is(err, app.ErrAlreadyDecided), errors.Is(err, app.ErrCannotVoid), errors.Is(err, app.ErrCannotPay):
		return problem.New(problem.VAL4014, err.Error())
	case errors.Is(err, app.ErrPlanOverlap):
		return problem.New(problem.VAL4012, "an active version of this plan already covers that time; end it first")
	case errors.Is(err, app.ErrSubscriptionState):
		return problem.New(problem.VAL4032, err.Error())
	case errors.Is(err, app.ErrNotQueued):
		return problem.New(problem.VAL4033, err.Error())
	case errors.Is(err, app.ErrOverCredit):
		return problem.New(problem.VAL4034, err.Error())
	case errors.Is(err, app.ErrFinanceLeadRequired):
		return problem.New(problem.AUTH4026, "a finance lead must approve a credit note this size")
	case errors.Is(err, app.ErrCannotCredit), errors.Is(err, app.ErrNotFailed):
		return problem.New(problem.VAL4014, err.Error())
	}
	return err
}

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, problem.New(problem.VAL4000, fmt.Sprintf("%s must be a UUID", what))
	}
	return id, nil
}

// Profiles.

func profileResponse(p app.Profile) BillingProfile {
	out := BillingProfile{TenantId: p.TenantID.String(), CountryCode: p.CountryCode, Currency: p.Currency, Timezone: p.Timezone,
		BillingDay: p.BillingDay, Mode: BillingProfileMode(p.Mode), PaymentTermsDays: p.PaymentTermsDays, AutoPay: p.AutoPay,
		BillingEmail: p.BillingEmail, BillingName: p.BillingName, AutoPaySources: []BillingProfileAutoPaySources{}}
	for _, s := range p.AutoPaySources {
		out.AutoPaySources = append(out.AutoPaySources, BillingProfileAutoPaySources(s))
	}
	if p.AutoPayCardID != nil {
		card := p.AutoPayCardID.String()
		out.AutoPayCardId = &card
	}
	if p.TaxPin != "" {
		out.TaxPin = &p.TaxPin
	}
	if p.PostalAddress != "" {
		out.PostalAddress = &p.PostalAddress
	}
	return out
}

func (h *Handlers) GetBillingProfile(ctx context.Context, req GetBillingProfileRequestObject) (GetBillingProfileResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	p, err := h.app.GetProfile(ctx, callerFromContext(ctx), tenant)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetBillingProfile200JSONResponse(profileResponse(p)), nil
}

func (h *Handlers) UpdateBillingProfile(ctx context.Context, req UpdateBillingProfileRequestObject) (UpdateBillingProfileResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	b := req.Body
	c := domain.ProfileChange{BillingDay: b.BillingDay, BillingEmail: b.BillingEmail, BillingName: b.BillingName,
		TaxPin: b.TaxPin, PostalAddress: b.PostalAddress, AutoPay: b.AutoPay}
	if b.AutoPayCardId != nil {
		card := *b.AutoPayCardId
		c.AutoPayCardID = &card
	}
	if b.AutoPaySources != nil {
		c.AutoPaySources = []string{}
		for _, s := range *b.AutoPaySources {
			c.AutoPaySources = append(c.AutoPaySources, string(s))
		}
	}
	p, err := h.app.UpdateProfile(ctx, callerFromContext(ctx), sessionFromContext(ctx), tenant, c)
	if err != nil {
		return nil, toProblem(err)
	}
	return UpdateBillingProfile200JSONResponse(profileResponse(p)), nil
}

// Plans.

func planResponse(p app.Plan) Plan {
	out := Plan{Id: p.ID.String(), Code: p.Code, Name: p.Name, CountryCode: p.CountryCode, Currency: p.Currency,
		Interval: PlanInterval(p.Interval), PriceMinor: p.PriceMinor, PricesIncludeTax: p.PricesIncludeTax,
		EffectiveFrom: p.EffectiveFrom, EffectiveTo: p.EffectiveTo, Status: PlanStatus(p.Status), CreatedBy: p.CreatedBy.String(),
		DecidedAt: p.DecidedAt}
	if p.DecidedBy != nil {
		s := p.DecidedBy.String()
		out.DecidedBy = &s
	}
	return out
}

func planList(ps []app.Plan) PlanList {
	out := PlanList{Items: make([]Plan, len(ps))}
	for i, p := range ps {
		out.Items[i] = planResponse(p)
	}
	return out
}

func (h *Handlers) ListPlans(ctx context.Context, req ListPlansRequestObject) (ListPlansResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	ps, err := h.app.ListPlans(ctx, callerFromContext(ctx), tenant)
	if err != nil {
		return nil, toProblem(err)
	}
	return ListPlans200JSONResponse(planList(ps)), nil
}

func (h *Handlers) ListStaffPlans(ctx context.Context, req ListStaffPlansRequestObject) (ListStaffPlansResponseObject, error) {
	var f app.PlanFilter
	if req.Params.Status != nil {
		f.Status = string(*req.Params.Status)
	}
	if req.Params.CountryCode != nil {
		f.CountryCode = *req.Params.CountryCode
	}
	ps, err := h.app.ListStaffPlans(ctx, callerFromContext(ctx), f)
	if err != nil {
		return nil, toProblem(err)
	}
	return ListStaffPlans200JSONResponse(planList(ps)), nil
}

func (h *Handlers) CreatePlan(ctx context.Context, req CreatePlanRequestObject) (CreatePlanResponseObject, error) {
	b := req.Body
	in := app.PlanInput{Code: b.Code, Name: b.Name, CountryCode: b.CountryCode, Interval: string(b.Interval),
		PriceMinor: b.PriceMinor, PricesIncludeTax: b.PricesIncludeTax, EffectiveFrom: b.EffectiveFrom, EffectiveTo: b.EffectiveTo}
	if b.Includes != nil {
		in.Includes = *b.Includes
	}
	p, err := h.app.CreatePlan(ctx, callerFromContext(ctx), in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreatePlan201JSONResponse(planResponse(p)), nil
}

func (h *Handlers) ApprovePlan(ctx context.Context, req ApprovePlanRequestObject) (ApprovePlanResponseObject, error) {
	id, err := parseID(req.PlanId, "planId")
	if err != nil {
		return nil, err
	}
	p, err := h.app.ApprovePlan(ctx, callerFromContext(ctx), sessionFromContext(ctx), id)
	if err != nil {
		return nil, toProblem(err)
	}
	return ApprovePlan200JSONResponse(planResponse(p)), nil
}

func (h *Handlers) RejectPlan(ctx context.Context, req RejectPlanRequestObject) (RejectPlanResponseObject, error) {
	id, err := parseID(req.PlanId, "planId")
	if err != nil {
		return nil, err
	}
	p, err := h.app.RejectPlan(ctx, callerFromContext(ctx), sessionFromContext(ctx), id)
	if err != nil {
		return nil, toProblem(err)
	}
	return RejectPlan200JSONResponse(planResponse(p)), nil
}

func (h *Handlers) EndPlan(ctx context.Context, req EndPlanRequestObject) (EndPlanResponseObject, error) {
	id, err := parseID(req.PlanId, "planId")
	if err != nil {
		return nil, err
	}
	p, err := h.app.EndPlan(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.EffectiveTo)
	if err != nil {
		return nil, toProblem(err)
	}
	return EndPlan200JSONResponse(planResponse(p)), nil
}

// Subscriptions.

func subscriptionResponse(s app.Subscription) Subscription {
	out := Subscription{Id: s.ID.String(), Kind: SubscriptionKind(s.Kind), Currency: s.Currency, Status: SubscriptionStatus(s.Status),
		StartedOn: openapi_types.Date{Time: s.StartedOn}, NextBillOn: openapi_types.Date{Time: s.NextBillOn}, CancelledAt: s.CancelledAt}
	if s.PlanID != nil {
		id, name := s.PlanID.String(), s.PlanName
		out.PlanId, out.PlanName = &id, &name
	}
	if s.Kind == "recurring_topup" {
		amount := s.AmountMinor
		out.AmountMinor = &amount
	}
	return out
}

func (h *Handlers) ListSubscriptions(ctx context.Context, req ListSubscriptionsRequestObject) (ListSubscriptionsResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	subs, err := h.app.ListSubscriptions(ctx, callerFromContext(ctx), tenant)
	if err != nil {
		return nil, toProblem(err)
	}
	out := SubscriptionList{Items: make([]Subscription, len(subs))}
	for i, s := range subs {
		out.Items[i] = subscriptionResponse(s)
	}
	return ListSubscriptions200JSONResponse(out), nil
}

func (h *Handlers) CreateSubscription(ctx context.Context, req CreateSubscriptionRequestObject) (CreateSubscriptionResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	in := app.NewSubscription{Kind: string(req.Body.Kind)}
	if req.Body.PlanId != nil {
		id, err := parseID(*req.Body.PlanId, "plan_id")
		if err != nil {
			return nil, err
		}
		in.PlanID = &id
	}
	if req.Body.AmountMinor != nil {
		in.AmountMinor = *req.Body.AmountMinor
	}
	s, err := h.app.CreateSubscription(ctx, callerFromContext(ctx), tenant, in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateSubscription201JSONResponse(subscriptionResponse(s)), nil
}

func (h *Handlers) subscriptionAction(ctx context.Context, tenantID, subID string,
	do func(ctx context.Context, user, tenant, id uuid.UUID) (app.Subscription, error)) (Subscription, error) {
	tenant, err := parseID(tenantID, "tenantId")
	if err != nil {
		return Subscription{}, err
	}
	id, err := parseID(subID, "subscriptionId")
	if err != nil {
		return Subscription{}, err
	}
	s, err := do(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return Subscription{}, toProblem(err)
	}
	return subscriptionResponse(s), nil
}

func (h *Handlers) CancelSubscription(ctx context.Context, req CancelSubscriptionRequestObject) (CancelSubscriptionResponseObject, error) {
	s, err := h.subscriptionAction(ctx, req.TenantId, req.SubscriptionId, h.app.CancelSubscription)
	if err != nil {
		return nil, err
	}
	return CancelSubscription200JSONResponse(s), nil
}

func (h *Handlers) PauseSubscription(ctx context.Context, req PauseSubscriptionRequestObject) (PauseSubscriptionResponseObject, error) {
	s, err := h.subscriptionAction(ctx, req.TenantId, req.SubscriptionId, h.app.PauseSubscription)
	if err != nil {
		return nil, err
	}
	return PauseSubscription200JSONResponse(s), nil
}

func (h *Handlers) ResumeSubscription(ctx context.Context, req ResumeSubscriptionRequestObject) (ResumeSubscriptionResponseObject, error) {
	s, err := h.subscriptionAction(ctx, req.TenantId, req.SubscriptionId, h.app.ResumeSubscription)
	if err != nil {
		return nil, err
	}
	return ResumeSubscription200JSONResponse(s), nil
}

// Assets.

func assetResponse(a app.Asset) Asset {
	out := Asset{Id: a.ID.String(), Kind: AssetKind(a.Kind), Label: a.Label, CountryCode: a.CountryCode,
		RevenueCode: AssetRevenueCode(a.RevenueCode), SourceType: a.SourceType, FeeMinor: a.FeeMinor, Currency: a.Currency,
		PricesIncludeTax: a.PricesIncludeTax, Interval: AssetInterval(a.Interval), Status: AssetStatus(a.Status),
		BillingStartsOn: openapi_types.Date{Time: a.BillingStartsOn}, NextBillOn: openapi_types.Date{Time: a.NextBillOn}}
	if a.OperatorCode != "" {
		out.OperatorCode = &a.OperatorCode
	}
	if a.ReleasedOn != nil {
		out.ReleasedOn = &openapi_types.Date{Time: *a.ReleasedOn}
	}
	return out
}

func (h *Handlers) ListAssets(ctx context.Context, req ListAssetsRequestObject) (ListAssetsResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	assets, err := h.app.ListAssets(ctx, callerFromContext(ctx), tenant)
	if err != nil {
		return nil, toProblem(err)
	}
	out := AssetList{Items: make([]Asset, len(assets))}
	for i, a := range assets {
		out.Items[i] = assetResponse(a)
	}
	return ListAssets200JSONResponse(out), nil
}

func (h *Handlers) CreateStaffAsset(ctx context.Context, req CreateStaffAssetRequestObject) (CreateStaffAssetResponseObject, error) {
	b := req.Body
	tenant, err := parseID(b.TenantId, "tenant_id")
	if err != nil {
		return nil, err
	}
	in := app.StaffAsset{TenantID: tenant, Asset: domain.Asset{Kind: string(b.Kind), Label: b.Label, RevenueCode: string(b.RevenueCode),
		FeeMinor: b.FeeMinor, PricesIncludeTax: b.PricesIncludeTax, Interval: string(b.Interval), BillingStartsOn: b.BillingStartsOn.Time}}
	if b.OperatorCode != nil {
		in.OperatorCode = *b.OperatorCode
	}
	a, err := h.app.CreateStaffAsset(ctx, callerFromContext(ctx), sessionFromContext(ctx), in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateStaffAsset201JSONResponse(assetResponse(a)), nil
}

func (h *Handlers) ReleaseStaffAsset(ctx context.Context, req ReleaseStaffAssetRequestObject) (ReleaseStaffAssetResponseObject, error) {
	id, err := parseID(req.AssetId, "assetId")
	if err != nil {
		return nil, err
	}
	a, err := h.app.ReleaseStaffAsset(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.ReleasedOn.Time)
	if err != nil {
		return nil, toProblem(err)
	}
	return ReleaseStaffAsset200JSONResponse(assetResponse(a)), nil
}

// eTIMS (task 9.10a).

func (h *Handlers) ListEtimsFailures(ctx context.Context, _ ListEtimsFailuresRequestObject) (ListEtimsFailuresResponseObject, error) {
	fails, err := h.app.ListETIMSFailures(ctx, callerFromContext(ctx))
	if err != nil {
		return nil, toProblem(err)
	}
	out := EtimsFailureList{Items: []EtimsFailure{}}
	for _, f := range fails {
		item := EtimsFailure{DocumentType: EtimsFailureDocumentType(f.DocumentType), Id: f.ID, TenantId: f.TenantID, Number: f.Number,
			CountryCode: f.CountryCode, Attempts: f.Attempts}
		var last map[string]any
		if json.Unmarshal(f.LastResponse, &last) == nil && last != nil {
			item.LastResponse = &last
		}
		out.Items = append(out.Items, item)
	}
	return ListEtimsFailures200JSONResponse(out), nil
}

func (h *Handlers) ResubmitEtims(ctx context.Context, req ResubmitEtimsRequestObject) (ResubmitEtimsResponseObject, error) {
	id, err := parseID(req.DocumentId, "documentId")
	if err != nil {
		return nil, err
	}
	if err := h.app.ResubmitETIMS(ctx, callerFromContext(ctx), sessionFromContext(ctx), string(req.DocumentType), id); err != nil {
		return nil, toProblem(err)
	}
	return ResubmitEtims204Response{}, nil
}

// Dunning's suspension queue (task 9.8).

func (h *Handlers) ListSuspensionQueue(ctx context.Context, req ListSuspensionQueueRequestObject) (ListSuspensionQueueResponseObject, error) {
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	var after *app.SuspensionCursor
	if req.Params.Cursor != nil {
		c, err := parseInvoiceCursor(*req.Params.Cursor)
		if err != nil {
			return nil, err
		}
		after = &app.SuspensionCursor{Since: c.IssuedAt, ID: c.ID}
	}
	page, err := h.app.ListSuspensionQueue(ctx, callerFromContext(ctx), after, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := SuspensionQueuePage{Items: []QueuedAsset{}}
	for _, q := range page.Items {
		out.Items = append(out.Items, QueuedAsset{Asset: assetResponse(q.Asset), TenantId: q.TenantID, InvoiceId: q.InvoiceID,
			InvoiceNumber: q.InvoiceNumber, Currency: q.Currency, OwedMinor: q.OwedMinor, Since: q.Since})
	}
	if page.Next != nil {
		next := base64.RawURLEncoding.EncodeToString([]byte(page.Next.Since.UTC().Format(time.RFC3339Nano) + "|" + page.Next.ID.String()))
		out.NextCursor = &next
	}
	return ListSuspensionQueue200JSONResponse(out), nil
}

func (h *Handlers) ConfirmSuspension(ctx context.Context, req ConfirmSuspensionRequestObject) (ConfirmSuspensionResponseObject, error) {
	id, err := parseID(req.AssetId, "assetId")
	if err != nil {
		return nil, err
	}
	a, err := h.app.ConfirmSuspension(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return ConfirmSuspension200JSONResponse(assetResponse(a)), nil
}

func (h *Handlers) DismissSuspension(ctx context.Context, req DismissSuspensionRequestObject) (DismissSuspensionResponseObject, error) {
	id, err := parseID(req.AssetId, "assetId")
	if err != nil {
		return nil, err
	}
	a, err := h.app.DismissSuspension(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return DismissSuspension200JSONResponse(assetResponse(a)), nil
}

// Invoices.

func (h *Handlers) VoidInvoice(ctx context.Context, req VoidInvoiceRequestObject) (VoidInvoiceResponseObject, error) {
	id, err := parseID(req.InvoiceId, "invoiceId")
	if err != nil {
		return nil, err
	}
	v, err := h.app.VoidInvoice(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return VoidInvoice200JSONResponse(VoidedInvoice{Id: v.ID, TenantId: v.TenantID, Number: v.Number, Status: VoidedInvoiceStatusVoid,
		VoidReason: v.VoidReason, VoidedBy: v.VoidedBy, VoidedAt: v.VoidedAt}), nil
}

// The client's invoices (task 9.7).

func (h *Handlers) ListInvoices(ctx context.Context, req ListInvoicesRequestObject) (ListInvoicesResponseObject, error) {
	f := app.InvoiceFilter{Limit: 50}
	if req.Params.Limit != nil {
		f.Limit = *req.Params.Limit
	}
	if req.Params.Status != nil {
		f.Status = string(*req.Params.Status)
	}
	if req.Params.Cursor != nil {
		c, err := parseInvoiceCursor(*req.Params.Cursor)
		if err != nil {
			return nil, err
		}
		f.Cursor = &c
	}
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	page, err := h.app.ListInvoices(ctx, callerFromContext(ctx), tenant, f)
	if err != nil {
		return nil, toProblem(err)
	}
	out := InvoicePage{Items: []Invoice{}}
	for _, inv := range page.Items {
		out.Items = append(out.Items, invoiceResponse(inv, false))
	}
	if page.Next != nil {
		next := base64.RawURLEncoding.EncodeToString([]byte(page.Next.IssuedAt.UTC().Format(time.RFC3339Nano) + "|" + page.Next.ID.String()))
		out.NextCursor = &next
	}
	return ListInvoices200JSONResponse(out), nil
}

func (h *Handlers) GetInvoice(ctx context.Context, req GetInvoiceRequestObject) (GetInvoiceResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.InvoiceId, "invoiceId")
	if err != nil {
		return nil, err
	}
	inv, err := h.app.GetInvoice(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetInvoice200JSONResponse(invoiceResponse(inv, true)), nil
}

func (h *Handlers) PayInvoiceFromWallet(ctx context.Context, req PayInvoiceFromWalletRequestObject) (PayInvoiceFromWalletResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.InvoiceId, "invoiceId")
	if err != nil {
		return nil, err
	}
	inv, err := h.app.PayInvoiceFromWallet(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return PayInvoiceFromWallet200JSONResponse(invoiceResponse(inv, true)), nil
}

func parseInvoiceCursor(s string) (app.InvoiceCursor, error) {
	bad := problem.New(problem.VAL4000, "cursor isn't one this API gave")
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return app.InvoiceCursor{}, bad
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return app.InvoiceCursor{}, bad
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return app.InvoiceCursor{}, bad
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return app.InvoiceCursor{}, bad
	}
	return app.InvoiceCursor{IssuedAt: t, ID: u}, nil
}

func invoiceResponse(inv app.Invoice, detail bool) Invoice {
	date := func(t *time.Time) *openapi_types.Date {
		if t == nil {
			return nil
		}
		return &openapi_types.Date{Time: *t}
	}
	out := Invoice{Id: inv.ID, Number: inv.Number, Kind: InvoiceKind(inv.Kind), Status: InvoiceStatus(inv.Status), Currency: inv.Currency,
		PeriodStart: date(inv.PeriodStart), PeriodEnd: date(inv.PeriodEnd), SubtotalMinor: inv.SubtotalMinor, TaxMinor: inv.TaxMinor,
		TotalMinor: inv.TotalMinor, PaidMinor: inv.PaidMinor, CreditedMinor: inv.CreditedMinor, OutstandingMinor: inv.OutstandingMinor,
		IssuedAt: inv.IssuedAt, DueAt: inv.DueAt, PaidAt: inv.PaidAt, VoidedAt: inv.VoidedAt}
	if !detail {
		return out
	}
	lines, pays := []InvoiceLine{}, []InvoicePayment{}
	for _, l := range inv.Lines {
		line := InvoiceLine{LineNo: l.LineNo, Description: l.Description, Quantity: l.Quantity, NetMinor: l.NetMinor, TaxMinor: l.TaxMinor,
			PeriodStart: date(l.PeriodStart), PeriodEnd: date(l.PeriodEnd)}
		if l.TaxCode != "" {
			code := l.TaxCode
			line.TaxCode = &code
		}
		lines = append(lines, line)
	}
	for _, p := range inv.Payments {
		pays = append(pays, InvoicePayment{Source: InvoicePaymentSource(p.Source), AmountMinor: p.AmountMinor, PaidAt: p.PaidAt})
	}
	out.Lines, out.Payments = &lines, &pays
	notes := []CreditNote{}
	for _, n := range inv.CreditNotes {
		notes = append(notes, creditNoteResponse(n))
	}
	out.CreditNotes = &notes
	return out
}

// Credit notes (task 9.9).

func creditNoteResponse(n app.CreditNote) CreditNote {
	out := CreditNote{Id: n.ID, TenantId: n.TenantID, InvoiceId: n.InvoiceID, InvoiceNumber: n.InvoiceNumber, Reason: n.Reason,
		Status: CreditNoteStatus(n.Status), NetMinor: n.NetMinor, TaxMinor: n.TaxMinor, ReceivableMinor: n.ReceivableMinor,
		WalletCreditMinor: n.WalletCreditMinor, CreatedBy: &n.CreatedBy, ApprovedBy: n.ApprovedBy, RejectedBy: n.RejectedBy,
		CreatedAt: n.CreatedAt, IssuedAt: n.IssuedAt, Lines: []CreditNoteLine{}}
	if n.Number != "" {
		out.Number = &n.Number
	}
	if n.RejectionReason != "" {
		out.RejectionReason = &n.RejectionReason
	}
	for _, l := range n.Lines {
		out.Lines = append(out.Lines, CreditNoteLine{LineNo: l.LineNo, Description: l.Description, NetMinor: l.NetMinor, TaxMinor: l.TaxMinor})
	}
	return out
}

func creditNotePage(p app.CreditNotePage) CreditNotePage {
	out := CreditNotePage{Items: []CreditNote{}}
	for _, n := range p.Items {
		out.Items = append(out.Items, creditNoteResponse(n))
	}
	if p.Next != nil {
		next := base64.RawURLEncoding.EncodeToString([]byte(p.Next.At.UTC().Format(time.RFC3339Nano) + "|" + p.Next.ID.String()))
		out.NextCursor = &next
	}
	return out
}

// page reads a list's limit and cursor.
func page(limit *int, cursor *string) (int, *app.CreditNoteCursor, error) {
	n := 50
	if limit != nil {
		n = *limit
	}
	if cursor == nil {
		return n, nil, nil
	}
	c, err := parseInvoiceCursor(*cursor)
	if err != nil {
		return 0, nil, err
	}
	return n, &app.CreditNoteCursor{At: c.IssuedAt, ID: c.ID}, nil
}

func (h *Handlers) ListCreditNotes(ctx context.Context, req ListCreditNotesRequestObject) (ListCreditNotesResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	limit, after, err := page(req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	p, err := h.app.ListCreditNotes(ctx, callerFromContext(ctx), tenant, after, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	return ListCreditNotes200JSONResponse(creditNotePage(p)), nil
}

func (h *Handlers) ListStaffCreditNotes(ctx context.Context, req ListStaffCreditNotesRequestObject) (ListStaffCreditNotesResponseObject, error) {
	limit, after, err := page(req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	p, err := h.app.ListStaffCreditNotes(ctx, callerFromContext(ctx), string(req.Params.Status), after, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	return ListStaffCreditNotes200JSONResponse(creditNotePage(p)), nil
}

func (h *Handlers) CreateCreditNote(ctx context.Context, req CreateCreditNoteRequestObject) (CreateCreditNoteResponseObject, error) {
	in := app.CreditNoteRequest{InvoiceID: req.Body.InvoiceId, Reason: req.Body.Reason}
	for _, l := range req.Body.Lines {
		in.Lines = append(in.Lines, app.CreditNoteLineRequest{LineNo: l.LineNo, NetMinor: l.NetMinor})
	}
	n, err := h.app.CreateCreditNote(ctx, callerFromContext(ctx), sessionFromContext(ctx), in)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateCreditNote201JSONResponse(creditNoteResponse(n)), nil
}

func (h *Handlers) ApproveCreditNote(ctx context.Context, req ApproveCreditNoteRequestObject) (ApproveCreditNoteResponseObject, error) {
	id, err := parseID(req.CreditNoteId, "creditNoteId")
	if err != nil {
		return nil, err
	}
	n, err := h.app.ApproveCreditNote(ctx, callerFromContext(ctx), sessionFromContext(ctx), id)
	if err != nil {
		return nil, toProblem(err)
	}
	return ApproveCreditNote200JSONResponse(creditNoteResponse(n)), nil
}

func (h *Handlers) RejectCreditNote(ctx context.Context, req RejectCreditNoteRequestObject) (RejectCreditNoteResponseObject, error) {
	id, err := parseID(req.CreditNoteId, "creditNoteId")
	if err != nil {
		return nil, err
	}
	n, err := h.app.RejectCreditNote(ctx, callerFromContext(ctx), sessionFromContext(ctx), id, req.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return RejectCreditNote200JSONResponse(creditNoteResponse(n)), nil
}

func (h *Handlers) CreateInvoicePayLink(ctx context.Context, req CreateInvoicePayLinkRequestObject) (CreateInvoicePayLinkResponseObject, error) {
	tenant, err := parseID(req.TenantId, "tenantId")
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.InvoiceId, "invoiceId")
	if err != nil {
		return nil, err
	}
	link, err := h.app.CreateInvoicePayLink(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	url := link.URL
	return CreateInvoicePayLink201JSONResponse(PayLink{Url: &url, ExpiresAt: link.ExpiresAt}), nil
}

// GetInvoicePdf implements StrictServerInterface (task 9.10b).
func (h *Handlers) GetInvoicePdf(ctx context.Context, req GetInvoicePdfRequestObject) (GetInvoicePdfResponseObject, error) {
	pdf, err := h.documentPDF(ctx, req.TenantId, req.InvoiceId, "invoiceId", "invoice")
	if err != nil {
		return nil, err
	}
	return GetInvoicePdf200ApplicationpdfResponse{Body: bytes.NewReader(pdf), ContentLength: int64(len(pdf))}, nil
}

// GetCreditNotePdf implements StrictServerInterface (task 9.10b).
func (h *Handlers) GetCreditNotePdf(ctx context.Context, req GetCreditNotePdfRequestObject) (GetCreditNotePdfResponseObject, error) {
	pdf, err := h.documentPDF(ctx, req.TenantId, req.CreditNoteId, "creditNoteId", "credit_note")
	if err != nil {
		return nil, err
	}
	return GetCreditNotePdf200ApplicationpdfResponse{Body: bytes.NewReader(pdf), ContentLength: int64(len(pdf))}, nil
}

func (h *Handlers) documentPDF(ctx context.Context, tenantID, docID, param, kind string) ([]byte, error) {
	tenant, err := parseID(tenantID, "tenantId")
	if err != nil {
		return nil, err
	}
	id, err := parseID(docID, param)
	if err != nil {
		return nil, err
	}
	pdf, err := h.app.DocumentPDF(ctx, callerFromContext(ctx), tenant, kind, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return pdf, nil
}

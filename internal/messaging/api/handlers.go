package api

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// Handlers implements StrictServerInterface over the use cases.
type Handlers struct {
	app *app.Service
}

// NewHandlers builds the handlers.
func NewHandlers(a *app.Service) *Handlers { return &Handlers{app: a} }

var _ StrictServerInterface = (*Handlers)(nil)

// messageIDPrefix is a message's public ID prefix (data model §1).
const messageIDPrefix = "msg"

func tenantOf(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, problem.New(problem.VAL4003, "no such account")
	}
	return id, nil
}

// toProblem maps the use cases' errors to their catalogue codes; anything
// else goes to respondProblem as SYS-9000.
func toProblem(err error) error {
	var r *app.Refused
	switch {
	case errors.As(err, &r):
		return problem.New(r.Code, r.Detail)
	case errors.Is(err, app.ErrNotFound):
		return problem.New(problem.VAL4003, "not found")
	case errors.Is(err, app.ErrPermissionDenied):
		return problem.New(problem.AUTH4024, "your role doesn't allow this")
	case errors.Is(err, app.ErrStepUpRequired):
		return problem.New(problem.AUTH4012, "confirm it's you again (step-up) to change limits")
	case errors.Is(err, app.ErrValidation):
		return problem.New(problem.VAL4000, err.Error())
	case errors.Is(err, app.ErrConflict):
		return problem.New(problem.VAL4028, err.Error())
	}
	return err
}

func str(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toAPIMessage(m app.Message) Message {
	out := Message{
		Id: messageIDPrefix + "_" + m.ID.String(), To: str(m.To), Network: str(m.Network), SenderId: m.SenderID,
		Text: str(m.Text), Purpose: Purpose(m.Purpose), Encoding: MessageEncoding(m.Encoding), Segments: m.Segments,
		Tokens: m.Tokens.String(), Status: MessageStatus(m.Status), ReasonCode: str(m.ReasonCode),
		ClientRef: str(m.ClientRef), CreatedAt: m.CreatedAt,
	}
	if m.Environment != "" {
		env := MessageEnvironment(m.Environment)
		out.Environment = &env
	}
	if m.CampaignID != uuid.Nil {
		out.CampaignId = str(m.CampaignID.String())
	}
	if m.ExplorerUser != uuid.Nil {
		out.ExplorerUserId = str(m.ExplorerUser.String())
	}
	self := "/v1/messaging/tenants/" + m.TenantID.String() + "/messages/" + out.Id
	out.Links = &struct {
		Balances *string `json:"balances,omitempty"`
		Self     string  `json:"self"`
		Timeline string  `json:"timeline"`
	}{Self: self, Timeline: self + "/timeline"}
	if b := m.AutoBuy; b != nil {
		out.AutoBuy = &struct {
			CostMinor     int64  `json:"cost_minor"`
			Currency      string `json:"currency"`
			Tokens        string `json:"tokens"`
			TransactionId string `json:"transaction_id"`
		}{CostMinor: b.CostMinor, Currency: b.Currency, Tokens: b.Tokens.String(), TransactionId: b.TransactionID.String()}
		out.Links.Balances = str("/v1/ledger/tenants/" + m.TenantID.String() + "/balances")
	}
	for _, t := range []struct {
		v   *time.Time
		dst **time.Time
	}{{&m.SendAfter, &out.SendAfter}, {&m.SentAt, &out.SentAt}, {&m.FinalAt, &out.FinalAt}} {
		if !t.v.IsZero() {
			v := *t.v
			*t.dst = &v
		}
	}
	return out
}

func outside(o *OutsideWindow) domain.OutsideWindow {
	if o == nil {
		return ""
	}
	return domain.OutsideWindow(*o)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// SendMessage implements StrictServerInterface.
func (h *Handlers) SendMessage(ctx context.Context, req SendMessageRequestObject) (SendMessageResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	b := req.Body
	m, err := h.app.SendMessage(ctx, callerFromContext(ctx), tenant, app.SendRequest{
		To: b.To, SenderID: b.SenderId, Text: b.Text, Purpose: domain.Purpose(b.Purpose),
		OutsideWindow: outside(b.OutsideWindow), ClientRef: deref(b.ClientRef),
	})
	if err != nil {
		return nil, toProblem(err)
	}
	return SendMessage202JSONResponse(toAPIMessage(m)), nil
}

// SendMessageBatch implements StrictServerInterface.
func (h *Handlers) SendMessageBatch(ctx context.Context, req SendMessageBatchRequestObject) (SendMessageBatchResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	b := req.Body
	items := make([]app.BatchItem, len(b.Messages))
	for i, m := range b.Messages {
		items[i] = app.BatchItem{To: m.To, Text: m.Text, ClientRef: deref(m.ClientRef)}
	}
	res, err := h.app.SendBatch(ctx, callerFromContext(ctx), tenant, app.BatchRequest{
		SenderID: b.SenderId, Purpose: domain.Purpose(b.Purpose), OutsideWindow: outside(b.OutsideWindow), Items: items,
	})
	if err != nil {
		return nil, toProblem(err)
	}
	out := SendMessageBatch202JSONResponse{Accepted: res.Accepted, Rejected: res.Rejected, Messages: []Message{}}
	for _, m := range res.Messages {
		out.Messages = append(out.Messages, toAPIMessage(m))
	}
	return out, nil
}

// GetMessage implements StrictServerInterface.
func (h *Handlers) GetMessage(ctx context.Context, req GetMessageRequestObject) (GetMessageResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := ids.ParsePrefixed(messageIDPrefix, req.MessageId)
	if err != nil {
		return nil, problem.New(problem.VAL4003, "no such message")
	}
	m, err := h.app.GetMessage(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetMessage200JSONResponse(toAPIMessage(m)), nil
}

// ListMessages implements StrictServerInterface.
func (h *Handlers) ListMessages(ctx context.Context, req ListMessagesRequestObject) (ListMessagesResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	p := req.Params
	f := app.ListFilter{ClientRef: deref(p.ClientRef), Cursor: deref(p.Cursor)}
	if p.Environment != nil {
		f.Environment = string(*p.Environment)
	}
	if p.Status != nil {
		f.Status = string(*p.Status)
	}
	if p.Limit != nil {
		f.Limit = *p.Limit
	}
	if p.CampaignId != nil {
		id, err := uuid.Parse(*p.CampaignId)
		if err != nil {
			return nil, problem.New(problem.VAL4000, "campaign_id must be a campaign's ID")
		}
		f.CampaignID = id
	}
	page, err := h.app.ListMessages(ctx, callerFromContext(ctx), tenant, f)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListMessages200JSONResponse{Messages: []Message{}, NextCursor: str(page.NextCursor)}
	for _, m := range page.Messages {
		out.Messages = append(out.Messages, toAPIMessage(m))
	}
	return out, nil
}

func toAPILimit(l app.Limit) Limit {
	return Limit{
		Id: l.ID.String(), Scope: l.Scope, ScopeRef: str(l.ScopeRef), Metric: l.Metric, Period: l.Period,
		Value: l.Value.String(), Hard: l.Hard, WarnPercent: l.WarnPercent, UpdatedAt: l.UpdatedAt,
	}
}

// ListLimits implements StrictServerInterface.
func (h *Handlers) ListLimits(ctx context.Context, req ListLimitsRequestObject) (ListLimitsResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	list, err := h.app.ListLimits(ctx, callerFromContext(ctx), tenant)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListLimits200JSONResponse{Limits: []Limit{}, TierCaps: []TierCap{}}
	for _, l := range list.Limits {
		out.Limits = append(out.Limits, toAPILimit(l))
	}
	for _, c := range list.TierCaps {
		out.TierCaps = append(out.TierCaps, TierCap{Metric: c.Metric, Period: c.Period, Value: int(c.Value)})
	}
	return out, nil
}

// SetLimit implements StrictServerInterface.
func (h *Handlers) SetLimit(ctx context.Context, req SetLimitRequestObject) (SetLimitResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	b := req.Body
	r := app.SetLimitRequest{
		Scope: string(b.Scope), ScopeRef: deref(b.ScopeRef), Metric: string(b.Metric), Period: string(b.Period),
		Value: b.Value, Hard: b.Hard == nil || *b.Hard,
	}
	if b.WarnPercent != nil {
		r.WarnPercent = *b.WarnPercent
	}
	l, created, err := h.app.SetLimit(ctx, callerFromContext(ctx), tenant, r)
	if err != nil {
		return nil, toProblem(err)
	}
	if created {
		return SetLimit201JSONResponse(toAPILimit(l)), nil
	}
	return SetLimit200JSONResponse(toAPILimit(l)), nil
}

// DeleteLimit implements StrictServerInterface.
func (h *Handlers) DeleteLimit(ctx context.Context, req DeleteLimitRequestObject) (DeleteLimitResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(req.LimitId)
	if err != nil {
		return nil, problem.New(problem.VAL4003, "no such limit")
	}
	if err := h.app.DeleteLimit(ctx, callerFromContext(ctx), tenant, id); err != nil {
		return nil, toProblem(err)
	}
	return DeleteLimit204Response{}, nil
}

// GetMessageTimeline implements StrictServerInterface.
func (h *Handlers) GetMessageTimeline(ctx context.Context, req GetMessageTimelineRequestObject) (GetMessageTimelineResponseObject, error) {
	tenant, err := tenantOf(req.TenantId)
	if err != nil {
		return nil, err
	}
	id, err := ids.ParsePrefixed(messageIDPrefix, req.MessageId)
	if err != nil {
		return nil, problem.New(problem.VAL4003, "no such message")
	}
	entries, err := h.app.MessageTimeline(ctx, callerFromContext(ctx), tenant, id)
	if err != nil {
		return nil, toProblem(err)
	}
	out := GetMessageTimeline200JSONResponse{MessageId: req.MessageId, Entries: []TimelineEntry{}}
	for _, e := range entries {
		x := TimelineEntry{At: e.At, Kind: TimelineEntryKind(e.Kind), ReasonCode: str(e.ReasonCode)}
		switch e.Kind {
		case app.TimelineStatus:
			st := MessageStatus(e.Status)
			x.Status = &st
		case app.TimelineHandOff:
			x.Queue, x.Attempt, x.Outcome = str(e.Queue), &e.Attempt, str(e.Outcome)
		case app.TimelineReport:
			effect := TimelineEntryEffect(e.Effect)
			x.ReportType, x.Outcome, x.Stat, x.Err, x.Effect = &e.ReportType, str(e.Outcome), str(e.Stat), str(e.Err), &effect
		case app.TimelineAutoBuy:
			cost := e.CostMinor
			x.Tokens, x.CostMinor, x.Currency, x.TransactionId = str(e.Tokens.String()), &cost, str(e.Currency), str(e.TransactionID.String())
		}
		out.Entries = append(out.Entries, x)
	}
	return out, nil
}

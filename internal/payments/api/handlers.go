package api

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
)

// Handlers implements StrictServerInterface over app.Service.
type Handlers struct {
	app *app.Service
}

// NewHandlers builds Handlers.
func NewHandlers(a *app.Service) *Handlers { return &Handlers{app: a} }

var _ StrictServerInterface = (*Handlers)(nil)

func (h *Handlers) GetTopupDetails(ctx context.Context, request GetTopupDetailsRequestObject) (GetTopupDetailsResponseObject, error) {
	d, err := h.app.TopupDetails(ctx, callerFromContext(ctx), parseOrNil(request.TenantId))
	if err != nil {
		return nil, toProblem(err)
	}
	return GetTopupDetails200JSONResponse{
		Rail: d.Rail, PaybillNumber: d.PaybillNumber, PaybillName: d.PaybillName,
		AccountNumber: d.AccountNumber, Currency: d.Currency,
	}, nil
}

func (h *Handlers) CreateTopup(ctx context.Context, request CreateTopupRequestObject) (CreateTopupResponseObject, error) {
	var (
		top app.Topup
		err error
	)
	if c, ok := clientFromContext(ctx); ok {
		top, err = h.app.StartClientTopup(ctx, c, parseOrNil(request.TenantId), request.Params.IdempotencyKey, request.Body.AmountMinor, request.Body.PayerPhone)
	} else {
		top, err = h.app.StartTopup(ctx, callerFromContext(ctx), parseOrNil(request.TenantId), request.Params.IdempotencyKey,
			request.Body.AmountMinor, request.Body.PayerPhone)
	}
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateTopup201JSONResponse(topupResponse(top)), nil
}

func (h *Handlers) GetTopup(ctx context.Context, request GetTopupRequestObject) (GetTopupResponseObject, error) {
	var (
		top app.Topup
		err error
	)
	if c, ok := clientFromContext(ctx); ok {
		top, err = h.app.GetClientTopup(ctx, c, parseOrNil(request.TenantId), parseOrNil(request.TopupId))
	} else {
		top, err = h.app.GetTopup(ctx, callerFromContext(ctx), parseOrNil(request.TenantId), parseOrNil(request.TopupId))
	}
	if err != nil {
		return nil, toProblem(err)
	}
	return GetTopup200JSONResponse(topupResponse(top)), nil
}

func (h *Handlers) ReceiveStkCallback(ctx context.Context, request ReceiveStkCallbackRequestObject) (ReceiveStkCallbackResponseObject, error) {
	cr, ok := callbackFromContext(ctx)
	if !ok {
		return nil, errors.New("api: the callback body wasn't kept (keepCallbackBody isn't wired)")
	}
	if err := h.app.HandleSTKCallback(ctx, parseOrNil(request.RailAccountId), request.Token, cr.clientIP, cr.body); err != nil {
		return nil, toProblem(err)
	}
	return ReceiveStkCallback200JSONResponse{"ResultCode": 0, "ResultDesc": "Accepted"}, nil
}

func (h *Handlers) ReceiveC2bValidation(ctx context.Context, request ReceiveC2bValidationRequestObject) (ReceiveC2bValidationResponseObject, error) {
	cr, ok := callbackFromContext(ctx)
	if !ok {
		return nil, errors.New("api: the callback body wasn't kept (keepCallbackBody isn't wired)")
	}
	accept, code, err := h.app.HandleC2BValidation(ctx, parseOrNil(request.RailAccountId), request.Token, cr.clientIP, cr.body)
	if err != nil {
		return nil, toProblem(err)
	}
	if !accept {
		return ReceiveC2bValidation200JSONResponse{"ResultCode": code, "ResultDesc": "Rejected"}, nil
	}
	return ReceiveC2bValidation200JSONResponse{"ResultCode": "0", "ResultDesc": "Accepted"}, nil
}

func (h *Handlers) ReceiveC2bConfirmation(ctx context.Context, request ReceiveC2bConfirmationRequestObject) (ReceiveC2bConfirmationResponseObject, error) {
	cr, ok := callbackFromContext(ctx)
	if !ok {
		return nil, errors.New("api: the callback body wasn't kept (keepCallbackBody isn't wired)")
	}
	if err := h.app.HandleC2BConfirmation(ctx, parseOrNil(request.RailAccountId), request.Token, cr.clientIP, cr.body); err != nil {
		return nil, toProblem(err)
	}
	return ReceiveC2bConfirmation200JSONResponse{"ResultCode": "0", "ResultDesc": "Accepted"}, nil
}

func (h *Handlers) ListSuspense(ctx context.Context, request ListSuspenseRequestObject) (ListSuspenseResponseObject, error) {
	cursor, limit := "", 0
	if request.Params.Cursor != nil {
		cursor = *request.Params.Cursor
	}
	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}
	notices, next, err := h.app.ListSuspense(ctx, callerFromContext(ctx), cursor, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListSuspense200JSONResponse{Notices: make([]SuspenseNotice, len(notices))}
	for i, n := range notices {
		out.Notices[i] = noticeResponse(n)
	}
	if next != "" {
		out.NextCursor = &next
	}
	return out, nil
}

func (h *Handlers) MatchCollectionNotice(ctx context.Context, request MatchCollectionNoticeRequestObject) (MatchCollectionNoticeResponseObject, error) {
	n, err := h.app.MatchNotice(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.NoticeId),
		request.Body.AccountNumber, request.Body.Reason)
	if err != nil {
		return nil, toProblem(err)
	}
	return MatchCollectionNotice200JSONResponse(noticeResponse(n)), nil
}

func (h *Handlers) CreateStatementImport(ctx context.Context, request CreateStatementImportRequestObject) (CreateStatementImportResponseObject, error) {
	b := request.Body
	sum, err := h.app.ImportStatement(ctx, callerFromContext(ctx), parseOrNil(b.RailAccountId), b.Date, []byte(b.Csv))
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateStatementImport201JSONResponse{Id: sum.ID.String(), Lines: sum.Lines, Matched: sum.Matched, ExceptionsOpened: sum.Exceptions}, nil
}

func (h *Handlers) ListReconExceptions(ctx context.Context, request ListReconExceptionsRequestObject) (ListReconExceptionsResponseObject, error) {
	status, cursor, limit := "", "", 0
	if request.Params.Status != nil {
		status = string(*request.Params.Status)
	}
	if request.Params.Cursor != nil {
		cursor = *request.Params.Cursor
	}
	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}
	list, next, err := h.app.ListReconExceptions(ctx, callerFromContext(ctx), status, cursor, limit)
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListReconExceptions200JSONResponse{Exceptions: make([]ReconException, len(list))}
	for i, e := range list {
		out.Exceptions[i] = reconExceptionResponse(e)
	}
	if next != "" {
		out.NextCursor = &next
	}
	return out, nil
}

func (h *Handlers) ResolveReconException(ctx context.Context, request ResolveReconExceptionRequestObject) (ResolveReconExceptionResponseObject, error) {
	e, err := h.app.ResolveReconException(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.ExceptionId),
		string(request.Body.Status), request.Body.Resolution)
	if err != nil {
		return nil, toProblem(err)
	}
	return ResolveReconException200JSONResponse(reconExceptionResponse(e)), nil
}

func reconExceptionResponse(e app.ReconException) ReconException {
	out := ReconException{
		Id: e.ID.String(), RailAccountId: e.RailAccountID.String(), Kind: ReconExceptionKind(e.Kind),
		Status: ReconExceptionStatus(e.Status), OpenedAt: e.OpenedAt, ResolvedAt: e.ResolvedAt,
		StatementLineId: e.StatementLineID, ReferenceType: nonEmpty(e.ReferenceType), Resolution: nonEmpty(e.Resolution),
	}
	if e.TenantID != nil {
		out.TenantId = nonEmpty(e.TenantID.String())
	}
	if e.ReferenceID != nil {
		out.ReferenceId = nonEmpty(e.ReferenceID.String())
	}
	if e.ResolvedBy != nil {
		out.ResolvedBy = nonEmpty(e.ResolvedBy.String())
	}
	return out
}

func (h *Handlers) CreateCheckoutLink(ctx context.Context, request CreateCheckoutLinkRequestObject) (CreateCheckoutLinkResponseObject, error) {
	ttl := time.Duration(0)
	if request.Body.ExpiresInMinutes != nil {
		ttl = time.Duration(*request.Body.ExpiresInMinutes) * time.Minute
	}
	var (
		l   app.CheckoutLink
		err error
	)
	if c, ok := clientFromContext(ctx); ok {
		l, err = h.app.CreateClientCheckoutLink(ctx, c, parseOrNil(request.TenantId), request.Body.AmountMinor, ttl)
	} else {
		l, err = h.app.CreateCheckoutLink(ctx, callerFromContext(ctx), parseOrNil(request.TenantId), request.Body.AmountMinor, ttl)
	}
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateCheckoutLink201JSONResponse{
		LinkId: l.LinkID.String(), Token: l.Token, Url: l.URL, AmountMinor: l.AmountMinor, Currency: l.Currency, ExpiresAt: l.ExpiresAt,
	}, nil
}

func (h *Handlers) GetCheckout(ctx context.Context, request GetCheckoutRequestObject) (GetCheckoutResponseObject, error) {
	v, err := h.app.GetCheckout(ctx, request.Token)
	if err != nil {
		return nil, toProblem(err)
	}
	return GetCheckout200JSONResponse{
		AmountMinor: v.AmountMinor, Currency: v.Currency, Payee: v.Payee, AccountReference: v.AccountReference,
		Status: CheckoutStatus(v.Status), ExpiresAt: v.ExpiresAt,
	}, nil
}

func (h *Handlers) CreateCheckoutPayment(ctx context.Context, request CreateCheckoutPaymentRequestObject) (CreateCheckoutPaymentResponseObject, error) {
	p, err := h.app.PayCheckout(ctx, request.Token, request.Params.IdempotencyKey, request.Body.PayerPhone)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateCheckoutPayment201JSONResponse(checkoutPaymentResponse(p)), nil
}

func (h *Handlers) GetCheckoutPayment(ctx context.Context, request GetCheckoutPaymentRequestObject) (GetCheckoutPaymentResponseObject, error) {
	p, err := h.app.GetCheckoutPayment(ctx, request.Token, parseOrNil(request.PaymentId))
	if err != nil {
		return nil, toProblem(err)
	}
	return GetCheckoutPayment200JSONResponse(checkoutPaymentResponse(p)), nil
}

// checkoutPaymentResponse shows the payer the status only: no receipt,
// no phone number.
func checkoutPaymentResponse(p app.Topup) CheckoutPayment {
	return CheckoutPayment{PaymentId: p.ID.String(), Status: CheckoutPaymentStatus(p.Status), ErrorCode: nonEmpty(p.ErrorCode)}
}

func noticeResponse(n app.Notice) SuspenseNotice {
	out := SuspenseNotice{
		Id: n.ID.String(), Receipt: n.Receipt, AmountMinor: n.AmountMinor, Currency: n.Currency,
		PaidAt: n.PaidAt, Status: SuspenseNoticeStatus(n.Status),
		BillRef: nonEmpty(n.BillRef), PayerName: nonEmpty(n.PayerName), PayerPhone: nonEmpty(n.PayerPhone),
	}
	if n.TenantID != nil {
		id := n.TenantID.String()
		out.TenantId = &id
	}
	return out
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func topupResponse(t app.Topup) Topup {
	out := Topup{
		Id: t.ID.String(), Status: TopupStatus(t.Status), AmountMinor: t.AmountMinor, Currency: t.Currency,
		PayerPhone: t.PayerPhone, AccountReference: t.AccountReference, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
		CompletedAt: t.CompletedAt,
	}
	if t.Receipt != "" {
		out.Receipt = &t.Receipt
	}
	if t.ErrorCode != "" {
		out.ErrorCode = &t.ErrorCode
	}
	return out
}

// toProblem maps the app's errors to catalogue codes; anything else
// passes through to respondProblem as SYS-9000.
func toProblem(err error) error {
	switch {
	case errors.Is(err, app.ErrNotFound):
		return problem.New(problem.VAL4003, "not found")
	case errors.Is(err, app.ErrNotReserved):
		return problem.New(problem.VAL4029, "a sandbox top-up prompts only the reserved test numbers")
	case errors.Is(err, app.ErrPayerNotAllowed):
		return problem.New(problem.VAL4030, "a live API top-up prompts only a number on the account's payer allowlist")
	case errors.Is(err, app.ErrAllowlistFull):
		return problem.New(problem.VAL4031, "the payer allowlist holds at most 20 numbers")
	case errors.Is(err, app.ErrOverAPIMaximum):
		return problem.New(problem.PAY6509, "over the maximum for an API top-up")
	case errors.As(err, new(*app.TooManyTopups)):
		var tm *app.TooManyTopups
		errors.As(err, &tm)
		p := problem.New(problem.RATE4290, "too many API top-ups for this account in the last hour; retry after the time given in Retry-After")
		p.RetryAfter = tm.RetryAfter
		return p
	case errors.Is(err, app.ErrLiveClientTopups):
		return problem.New(problem.AUTH4016, "this country takes no live API top-ups; use a sandbox credential or the dashboard")
	case errors.Is(err, app.ErrPermissionDenied):
		return problem.New(problem.AUTH4024, "your role in this account doesn't allow this")
	case errors.Is(err, app.ErrNotStaff):
		return problem.New(problem.AUTH4025, "only VASPRO staff can do this")
	case errors.Is(err, app.ErrTopupUnavailable):
		return problem.New(problem.PAY6507, "top-ups aren't available for this account right now")
	case errors.Is(err, app.ErrBadCallback):
		return problem.New(problem.AUTH4013, "the callback isn't from the rail")
	case errors.Is(err, app.ErrIdempotencyConflict):
		return problem.New(problem.VAL4001, err.Error())
	case errors.Is(err, app.ErrStepUpRequired):
		return problem.New(problem.AUTH4012, "verify again (step-up) first")
	case errors.Is(err, app.ErrNoticeDecided):
		return problem.New(problem.VAL4014, "the payment was already matched")
	case errors.Is(err, app.ErrSuspenseNotPosted):
		return problem.New(problem.PAY6507, "the payment isn't in suspense in the ledger yet; try again shortly")
	case errors.Is(err, app.ErrStatementImported):
		return problem.New(problem.VAL4017, err.Error())
	case errors.Is(err, app.ErrExceptionClosed):
		return problem.New(problem.VAL4014, "the exception is already closed")
	case errors.Is(err, app.ErrCheckoutPaid):
		return problem.New(problem.VAL4014, "this link has been paid")
	case errors.Is(err, app.ErrTooManyAttempts):
		return problem.New(problem.RATE4290, "too many payment attempts on this link")
	case errors.Is(err, app.ErrValidation):
		return problem.New(problem.VAL4000, err.Error())
	}
	return err
}

// parseOrNil reads a path ID; one that isn't a UUID names nothing, and
// uuid.Nil goes on so the access check answers it as not found.
func parseOrNil(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// Pay now on VASPRO's invoices (task 9.7-2).

func (h *Handlers) GetInvoiceCheckout(ctx context.Context, request GetInvoiceCheckoutRequestObject) (GetInvoiceCheckoutResponseObject, error) {
	v, err := h.app.GetInvoiceCheckout(ctx, request.Token)
	if err != nil {
		return nil, toProblem(err)
	}
	out := InvoiceCheckout{Status: InvoiceCheckoutStatus(v.Status)}
	if v.Status != "open" {
		return GetInvoiceCheckout200JSONResponse(out), nil
	}
	lines := make([]struct {
		Description string `json:"description"`
		NetMinor    int64  `json:"net_minor"`
		Quantity    string `json:"quantity"`
		TaxMinor    int64  `json:"tax_minor"`
	}, len(v.Lines))
	for i, l := range v.Lines {
		lines[i].Description, lines[i].Quantity, lines[i].NetMinor, lines[i].TaxMinor = l.Description, l.Quantity, l.NetMinor, l.TaxMinor
	}
	out.Number, out.Payee, out.AccountReference, out.BillToName, out.Currency = &v.Number, &v.Payee, &v.AccountReference, &v.BillToName, &v.Currency
	out.SubtotalMinor, out.TaxMinor, out.TotalMinor, out.OutstandingMinor, out.PayMinor = &v.SubtotalMinor, &v.TaxMinor, &v.TotalMinor, &v.OutstandingMinor, &v.PayMinor
	out.IssuedAt, out.DueAt, out.Lines = &v.IssuedAt, v.DueAt, &lines
	return GetInvoiceCheckout200JSONResponse(out), nil
}

func (h *Handlers) CreateInvoiceCheckoutPayment(ctx context.Context, request CreateInvoiceCheckoutPaymentRequestObject) (CreateInvoiceCheckoutPaymentResponseObject, error) {
	p, err := h.app.PayInvoiceCheckout(ctx, request.Token, request.Params.IdempotencyKey, request.Body.PayerPhone)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateInvoiceCheckoutPayment201JSONResponse(checkoutPaymentResponse(p)), nil
}

func (h *Handlers) GetInvoiceCheckoutPayment(ctx context.Context, request GetInvoiceCheckoutPaymentRequestObject) (GetInvoiceCheckoutPaymentResponseObject, error) {
	p, err := h.app.GetInvoiceCheckoutPayment(ctx, request.Token, parseOrNil(request.PaymentId))
	if err != nil {
		return nil, toProblem(err)
	}
	return GetInvoiceCheckoutPayment200JSONResponse(checkoutPaymentResponse(p)), nil
}

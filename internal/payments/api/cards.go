package api

import (
	"context"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
)

// Card payments (task 9.7b-1).

func (h *Handlers) CreateCardTopup(ctx context.Context, request CreateCardTopupRequestObject) (CreateCardTopupResponseObject, error) {
	save := request.Body.SaveCard != nil && *request.Body.SaveCard
	top, err := h.app.StartCardTopup(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.TenantId),
		request.Params.IdempotencyKey, request.Body.AmountMinor, save)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateCardTopup201JSONResponse(cardTopupResponse(top)), nil
}

func cardTopupResponse(top app.CardTopup) CardTopup {
	return CardTopup{PaymentId: top.ID.String(), Status: CardTopupStatus(top.Status), AmountMinor: top.AmountMinor,
		FeeMinor: top.FeeMinor, Currency: top.Currency, Provider: top.Provider, RedirectUrl: nonEmpty(top.RedirectURL)}
}

func (h *Handlers) ListCards(ctx context.Context, request ListCardsRequestObject) (ListCardsResponseObject, error) {
	cards, err := h.app.ListCards(ctx, callerFromContext(ctx), parseOrNil(request.TenantId))
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListCards200JSONResponse{Items: []SavedCard{}}
	for _, c := range cards {
		out.Items = append(out.Items, SavedCard{Id: c.ID.String(), Provider: c.Provider, Brand: c.Brand, Last4: c.Last4,
			ExpMonth: c.ExpMonth, ExpYear: c.ExpYear, Status: SavedCardStatus(c.Status)})
	}
	return out, nil
}

func (h *Handlers) RemoveCard(ctx context.Context, request RemoveCardRequestObject) (RemoveCardResponseObject, error) {
	if err := h.app.RemoveCard(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.TenantId), parseOrNil(request.CardId)); err != nil {
		return nil, toProblem(err)
	}
	return RemoveCard204Response{}, nil
}

func (h *Handlers) CreateInvoiceCheckoutCardPayment(ctx context.Context, request CreateInvoiceCheckoutCardPaymentRequestObject) (CreateInvoiceCheckoutCardPaymentResponseObject, error) {
	top, err := h.app.PayInvoiceCheckoutByCard(ctx, request.Token, request.Params.IdempotencyKey)
	if err != nil {
		return nil, toProblem(err)
	}
	return CreateInvoiceCheckoutCardPayment201JSONResponse(CardCheckoutPayment{PaymentId: top.ID.String(),
		Status: CardCheckoutPaymentStatus(top.Status), RedirectUrl: nonEmpty(top.RedirectURL)}), nil
}

// mountCardRoutes serves the card providers' notifications, read raw
// (body or query, and headers) for their signatures, and the page the
// payer returns to, which asks the provider before it says anything.
func mountCardRoutes(r chi.Router, a *app.Service) {
	callback := func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			problem.Respond(w, req, problem.New(problem.VAL4000, "the request body could not be read"))
			return
		}
		ack, err := a.HandleCardCallback(req.Context(), chi.URLParam(req, "provider"), chi.URLParam(req, "token"),
			adapters.CardNotification{Header: req.Header, Query: req.URL.Query(), Body: body})
		switch {
		case errors.Is(err, app.ErrBadCallback):
			problem.Respond(w, req, problem.New(problem.AUTH4013, "not the card provider's notification"))
		case err != nil:
			slog.ErrorContext(req.Context(), "payments: a card notification failed; the provider retries", "error", err)
			problem.Respond(w, req, problem.New(problem.SYS9000, "An unexpected error occurred."))
		case len(ack.Body) > 0:
			w.Header().Set("Content-Type", ack.ContentType)
			_, _ = w.Write(ack.Body)
		default:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("OK"))
		}
	}
	r.Post("/v1/payments/callbacks/cards/{provider}/{token}", callback)
	r.Get("/v1/payments/callbacks/cards/{provider}/{token}", callback)

	r.Get("/pay/card/return/{intentId}", func(w http.ResponseWriter, req *http.Request) {
		data, status := cardReturnData{}, http.StatusOK
		id, err := uuid.Parse(chi.URLParam(req, "intentId"))
		var top app.Topup
		if err == nil {
			top, err = a.VerifyCardPayment(req.Context(), id)
		}
		switch {
		case err == nil:
			data.Status = top.Status
		case errors.Is(err, app.ErrNotFound), id == uuid.Nil:
			data.Status, status = "unknown", http.StatusNotFound
		default:
			slog.ErrorContext(req.Context(), "payments: verifying a card payment", "error", err)
			data.Status = "pending"
		}
		securityHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = cardReturnPage.Execute(w, data)
	})
}

type cardReturnData struct{ Status string }

var cardReturnPage = template.Must(template.New("card-return").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Card payment</title>
<link rel="stylesheet" href="/pay/static/checkout.css">
</head>
<body>
<main>
{{if eq .Status "succeeded"}}<h1>Paid. Thank you.</h1>
{{else if eq .Status "pending"}}<h1>We're waiting for the card provider.</h1><p>Refresh in a moment, or check your dashboard.</p>
{{else if eq .Status "cancelled"}}<h1>The payment was cancelled.</h1><p>Nothing was charged. You can try again.</p>
{{else if eq .Status "unknown"}}<h1>This isn't a payment we know.</h1>
{{else}}<h1>The payment didn't go through.</h1><p>Nothing was charged. You can try again.</p>
{{end}}
</main>
</body>
</html>
`))

package api

import (
	"context"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/app"
)

// The payer allowlist (task 8.2c-2): dashboard sessions only.

func (h *Handlers) ListPayers(ctx context.Context, request ListPayersRequestObject) (ListPayersResponseObject, error) {
	payers, err := h.app.ListPayers(ctx, callerFromContext(ctx), parseOrNil(request.TenantId))
	if err != nil {
		return nil, toProblem(err)
	}
	out := ListPayers200JSONResponse{Payers: make([]Payer, len(payers))}
	for i, p := range payers {
		out.Payers[i] = payerResponse(p)
	}
	return out, nil
}

func (h *Handlers) AddPayer(ctx context.Context, request AddPayerRequestObject) (AddPayerResponseObject, error) {
	p, created, err := h.app.AddPayer(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.TenantId), request.Body.Phone)
	if err != nil {
		return nil, toProblem(err)
	}
	if created {
		return AddPayer201JSONResponse(payerResponse(p)), nil
	}
	return AddPayer200JSONResponse(payerResponse(p)), nil
}

func (h *Handlers) RemovePayer(ctx context.Context, request RemovePayerRequestObject) (RemovePayerResponseObject, error) {
	if err := h.app.RemovePayer(ctx, callerFromContext(ctx), sessionFromContext(ctx), parseOrNil(request.TenantId), parseOrNil(request.PayerId)); err != nil {
		return nil, toProblem(err)
	}
	return RemovePayer204Response{}, nil
}

func payerResponse(p app.Payer) Payer {
	return Payer{Id: p.ID.String(), Phone: p.Phone, CreatedBy: p.CreatedBy.String(), CreatedAt: p.CreatedAt}
}

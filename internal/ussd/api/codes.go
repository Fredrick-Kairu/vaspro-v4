package api

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// codePrefix is a USSD code's public ID prefix.
const codePrefix = "ucd"

// defaultPoolPage is a page of the pool when the caller names none.
const defaultPoolPage = 100

// ClaimUssdCode implements ServerInterface.
func (h *AppsHandler) ClaimUssdCode(w http.ResponseWriter, r *http.Request, tenantID TenantID, _ ClaimUssdCodeParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	var b ClaimUssdCodeRequest
	if !decode(w, r, &b) {
		return
	}
	n := app.NewCode{Kind: domain.Kind(b.Kind), Parent: b.Parent, Extension: b.Extension}
	if b.Environment != nil {
		n.Environment = string(*b.Environment)
	}
	c, err := h.Apps.Claim(r.Context(), callerFrom(r), tenant, n)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusCreated, codeView(c))
}

// ListUssdCodes implements ServerInterface.
func (h *AppsHandler) ListUssdCodes(w http.ResponseWriter, r *http.Request, tenantID TenantID, params ListUssdCodesParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	env := ""
	if params.Environment != nil {
		env = string(*params.Environment)
	}
	codes, err := h.Apps.Codes(r.Context(), callerFrom(r), tenant, env)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := UssdCodeList{Codes: make([]UssdCode, 0, len(codes))}
	for _, c := range codes {
		out.Codes = append(out.Codes, codeView(c))
	}
	respond(w, http.StatusOK, out)
}

// GetUssdCode implements ServerInterface.
func (h *AppsHandler) GetUssdCode(w http.ResponseWriter, r *http.Request, tenantID TenantID, codeID CodeID) {
	tenant, id, ok := h.codeIDs(w, r, tenantID, codeID)
	if !ok {
		return
	}
	c, err := h.Apps.Code(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, codeView(c))
}

// SetUssdCodeApp implements ServerInterface.
func (h *AppsHandler) SetUssdCodeApp(w http.ResponseWriter, r *http.Request, tenantID TenantID, codeID CodeID, _ SetUssdCodeAppParams) {
	tenant, id, ok := h.codeIDs(w, r, tenantID, codeID)
	if !ok {
		return
	}
	var b SetUssdCodeAppRequest
	if !decode(w, r, &b) {
		return
	}
	var appID *uuid.UUID
	if b.AppId != nil {
		a, err := ids.ParsePrefixed(appPrefix, *b.AppId)
		if err != nil {
			problem.Respond(w, r, problem.New(problem.VAL4000, "no such app in this account"))
			return
		}
		appID = &a
	}
	c, err := h.Apps.AttachApp(r.Context(), callerFrom(r), tenant, id, appID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, codeView(c))
}

// ReleaseUssdCode implements ServerInterface.
func (h *AppsHandler) ReleaseUssdCode(w http.ResponseWriter, r *http.Request, tenantID TenantID, codeID CodeID, _ ReleaseUssdCodeParams) {
	tenant, id, ok := h.codeIDs(w, r, tenantID, codeID)
	if !ok {
		return
	}
	c, err := h.Apps.Release(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, codeView(c))
}

// ListFreeUssdCodes implements ServerInterface.
func (h *AppsHandler) ListFreeUssdCodes(w http.ResponseWriter, r *http.Request, tenantID TenantID, parent string, params ListFreeUssdCodesParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	env, after, limit := "", 0, defaultPoolPage
	if params.Environment != nil {
		env = string(*params.Environment)
	}
	if params.After != nil {
		after = *params.After
	}
	if params.Limit != nil {
		limit = *params.Limit
	}
	free, err := h.Apps.FreeCodes(r.Context(), callerFrom(r), tenant, env, parent, domain.Kind(params.Kind), after, limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := FreeUssdCodeList{Free: make([]struct {
		Code          string `json:"code"`
		ExtensionFrom int    `json:"extension_from"`
		ExtensionTo   int    `json:"extension_to"`
	}, 0, len(free))}
	for _, s := range free {
		out.Free = append(out.Free, struct {
			Code          string `json:"code"`
			ExtensionFrom int    `json:"extension_from"`
			ExtensionTo   int    `json:"extension_to"`
		}{Code: app.Dialled(parent, s), ExtensionFrom: s.From, ExtensionTo: s.To})
	}
	if len(free) == limit {
		last := free[len(free)-1].To
		out.NextAfter = &last
	}
	respond(w, http.StatusOK, out)
}

func (h *AppsHandler) codeIDs(w http.ResponseWriter, r *http.Request, tenantRaw, codeRaw string) (uuid.UUID, uuid.UUID, bool) {
	tenant, ok := h.tenant(w, r, tenantRaw)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	id, err := ids.ParsePrefixed(codePrefix, codeRaw)
	if err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
		return uuid.Nil, uuid.Nil, false
	}
	return tenant, id, true
}

func codeView(c app.Code) UssdCode {
	v := UssdCode{Id: codePrefix + "_" + c.ID.String(), Environment: Environment(c.Environment), Kind: UssdCodeKind(c.Kind),
		Status: UssdCodeStatus(c.Status), Code: c.Dialled, Network: nullable(c.Network), Reason: nullable(c.Reason),
		Parent: nullable(c.Parent), AllocatedAt: c.AllocatedAt, ReleasedAt: c.ReleasedAt}
	if c.Parent != "" {
		from, to := c.From, c.To
		v.ExtensionFrom, v.ExtensionTo = &from, &to
	}
	if c.AppID != nil {
		a := appPrefix + "_" + c.AppID.String()
		v.AppId = &a
	}
	return v
}

// GetUssdStatus implements ServerInterface (task 11.7).
func (h *AppsHandler) GetUssdStatus(w http.ResponseWriter, r *http.Request, tenantID TenantID) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	st, err := h.Apps.Status(r.Context(), callerFrom(r), tenant)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := UssdStatus{
		Alert: UssdStatusAlert(st.Alert), TokensAvailable: st.TokensAvailable.String(), DailyAverageTokens: st.DailyAverage.String(),
		LowBalanceDays: st.LowBalanceDays, AutoBuy: st.AutoBuy,
	}
	if st.Level != nil {
		level := st.Level.String()
		out.LowBalanceLevel = &level
	}
	respond(w, http.StatusOK, out)
}

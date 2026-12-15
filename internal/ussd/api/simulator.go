package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/app"
)

// simulationPrefix is a simulator session's public ID's (task 11.8).
const simulationPrefix = "usim"

// SimulatorService is the handset simulator's use cases (task 11.8).
type SimulatorService interface {
	Start(ctx context.Context, c app.Caller, tenant uuid.UUID, in app.SimStart) (app.SimScreen, error)
	Input(ctx context.Context, c app.Caller, tenant, id uuid.UUID, text string) (app.SimScreen, error)
	Cancel(ctx context.Context, c app.Caller, tenant, id uuid.UUID) (app.SimScreen, error)
}

var _ SimulatorService = (*app.Simulator)(nil)

// StartUssdSimulation implements ServerInterface.
func (h *AppsHandler) StartUssdSimulation(w http.ResponseWriter, r *http.Request, tenantID TenantID, _ StartUssdSimulationParams) {
	tenant, ok := h.tenant(w, r, tenantID)
	if !ok {
		return
	}
	var b SimulatorStart
	if !decode(w, r, &b) {
		return
	}
	in := app.SimStart{Code: deref(b.Code), PhoneNumber: deref(b.PhoneNumber), Network: deref(b.Network)}
	if b.Version != nil {
		in.Version = string(*b.Version)
	}
	if b.AppId != nil {
		a, err := ids.ParsePrefixed(appPrefix, *b.AppId)
		if err != nil {
			problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
			return
		}
		in.AppID = &a
	}
	s, err := h.Simulator.Start(r.Context(), callerFrom(r), tenant, in)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusCreated, screenView(s))
}

// SendUssdSimulationInput implements ServerInterface.
func (h *AppsHandler) SendUssdSimulationInput(w http.ResponseWriter, r *http.Request, tenantID TenantID, simulationID SimulationID, _ SendUssdSimulationInputParams) {
	tenant, id, ok := h.simIDs(w, r, tenantID, simulationID)
	if !ok {
		return
	}
	var b struct {
		Text *string `json:"text"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.Text == nil {
		problem.Respond(w, r, problem.New(problem.VAL4000, "text is required"))
		return
	}
	s, err := h.Simulator.Input(r.Context(), callerFrom(r), tenant, id, *b.Text)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, screenView(s))
}

// CancelUssdSimulation implements ServerInterface.
func (h *AppsHandler) CancelUssdSimulation(w http.ResponseWriter, r *http.Request, tenantID TenantID, simulationID SimulationID, _ CancelUssdSimulationParams) {
	tenant, id, ok := h.simIDs(w, r, tenantID, simulationID)
	if !ok {
		return
	}
	s, err := h.Simulator.Cancel(r.Context(), callerFrom(r), tenant, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, screenView(s))
}

func (h *AppsHandler) simIDs(w http.ResponseWriter, r *http.Request, tenantRaw, simRaw string) (uuid.UUID, uuid.UUID, bool) {
	tenant, ok := h.tenant(w, r, tenantRaw)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	id, err := ids.ParsePrefixed(simulationPrefix, simRaw)
	if err != nil {
		problem.Respond(w, r, problem.New(problem.VAL4003, "not found"))
		return uuid.Nil, uuid.Nil, false
	}
	return tenant, id, true
}

func screenView(s app.SimScreen) SimulatorScreen {
	out := SimulatorScreen{
		SessionId: simulationPrefix + "_" + s.SessionID.String(), Screen: s.Screen, Continue: s.Continue,
		Version: s.Version, Preview: s.Preview, EndedReason: s.EndedReason,
	}
	if s.Choices != nil {
		choices := make([]SimulatorChoice, len(s.Choices))
		for i, c := range s.Choices {
			choices[i] = SimulatorChoice{Input: c.Input, Branch: c.Branch}
		}
		out.Choices = &choices
	}
	return out
}

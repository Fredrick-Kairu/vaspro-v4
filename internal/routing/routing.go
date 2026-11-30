// Package routing gives each operator's routing fields for the SMS
// engine's queue hand-offs (ADR 0014): v3's network name, network_regex
// (sent also as gateway) and alert_type. The engine picks the SMSC,
// Safaricom route, CpId and packageId itself, so they aren't here; they
// are reference data in docs/reference/v3/ke-routes.
//
// The table is embedded data. An operator whose values aren't known yet is
// a placeholder, and sending to it is refused.
package routing

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/msisdn"
)

//go:embed data/ke-networks.json
var keNetworks []byte

// ErrRouteNotConfigured is an operator with no routing entry, or only a
// placeholder: nothing is sent to it.
var ErrRouteNotConfigured = errors.New("ROUTE_NOT_CONFIGURED: no routing configured for this network")

// Route is what a hand-off carries for its operator.
type Route struct {
	V3Network    string // sent as network
	NetworkRegex int    // sent as network_regex and gateway
	AlertType    string // TRANSACTIONAL or INTERNATIONAL
}

// Table is a country's routing entries by network.
type Table struct {
	routes       map[msisdn.Network]Route
	placeholders map[msisdn.Network]bool
}

type entry struct {
	Network      msisdn.Network `json:"network"`
	V3Network    string         `json:"v3_network"`
	NetworkRegex int            `json:"network_regex"`
	AlertType    string         `json:"alert_type"`
	Placeholder  bool           `json:"placeholder"`
}

// Parse reads a routing table. A configured entry has a network_regex of
// at least 1 and an alert type; a placeholder has neither.
func Parse(b []byte) (Table, error) {
	var doc struct {
		Provenance string  `json:"_provenance"`
		Networks   []entry `json:"networks"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Table{}, fmt.Errorf("routing: %w", err)
	}
	if len(doc.Networks) == 0 {
		return Table{}, errors.New("routing: no networks")
	}
	t := Table{routes: map[msisdn.Network]Route{}, placeholders: map[msisdn.Network]bool{}}
	for _, e := range doc.Networks {
		if e.Network == "" || e.V3Network == "" {
			return Table{}, fmt.Errorf("routing: an entry without a network or v3 network: %+v", e)
		}
		if t.Has(e.Network) {
			return Table{}, fmt.Errorf("routing: %s is listed twice", e.Network)
		}
		if e.Placeholder {
			if e.NetworkRegex != 0 || e.AlertType != "" {
				return Table{}, fmt.Errorf("routing: placeholder %s has values; drop placeholder or the values", e.Network)
			}
			t.placeholders[e.Network] = true
			continue
		}
		if e.NetworkRegex < 1 || (e.AlertType != "TRANSACTIONAL" && e.AlertType != "INTERNATIONAL") {
			return Table{}, fmt.Errorf("routing: %s needs network_regex >= 1 and alert_type TRANSACTIONAL or INTERNATIONAL", e.Network)
		}
		t.routes[e.Network] = Route{V3Network: e.V3Network, NetworkRegex: e.NetworkRegex, AlertType: e.AlertType}
	}
	return t, nil
}

var (
	keOnce  sync.Once
	keTable Table
	keErr   error
)

// KE is Kenya's table.
func KE() (Table, error) {
	keOnce.Do(func() { keTable, keErr = Parse(keNetworks) })
	return keTable, keErr
}

// For is the network's route, or ErrRouteNotConfigured when it has none
// or only a placeholder.
func (t Table) For(n msisdn.Network) (Route, error) {
	r, ok := t.routes[n]
	if !ok {
		return Route{}, fmt.Errorf("%w: %q", ErrRouteNotConfigured, n)
	}
	return r, nil
}

// Configured is every network with a route (not a placeholder), in name
// order: what a campaign may reach (task 7.11).
func (t Table) Configured() []msisdn.Network {
	out := make([]msisdn.Network, 0, len(t.routes))
	for n := range t.routes {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Has reports an entry for the network, placeholder or not.
func (t Table) Has(n msisdn.Network) bool {
	_, ok := t.routes[n]
	return ok || t.placeholders[n]
}

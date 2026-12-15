package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/outbox"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/store"
)

// EventSessionEnded is ussd_session.ended's type.
const EventSessionEnded = "ussd_session.ended"

// sweepBatch is how many due sessions a sweep takes per gateway.
const sweepBatch = 500

// sessionEnded is ussd_session.ended's data
// (docs/events/ussd_session.ended.schema.json).
type sessionEnded struct {
	TenantID      string    `json:"tenant_id"`
	Environment   string    `json:"environment"`
	SessionID     string    `json:"session_id"`
	Code          *string   `json:"code"`
	CodeID        *string   `json:"code_id"`
	AppID         *string   `json:"app_id"`
	Version       *int      `json:"version"`
	Network       string    `json:"network"`
	MSISDNHash    string    `json:"msisdn_hash"`
	Reason        string    `json:"reason"`
	Steps         int       `json:"steps"`
	Nodes         []string  `json:"nodes"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at"`
	TokensCharged string    `json:"tokens_charged"`
	Charge        string    `json:"charge"`
	Simulator     bool      `json:"simulator"`
}

// finish captures a held session's hold (task 11.7; once: a repeat is the
// ledger's replay), then records the session once (its event's ID is the
// session's, so a repeat writes nothing), counts it if it was held, and
// takes it off the index. A capture that fails leaves it all for the
// sweep.
func (s *Service) finish(ctx context.Context, ls adapters.LiveSession) error {
	if ls.Preview { // a live menu previewed leaves no record (task 11.8)
		return s.Sessions.Done(ctx, ls.Gateway, ls.GatewaySessionID)
	}
	charge, tokens := ChargeNone, "0"
	if ls.Held {
		var err error
		if charge, err = s.Charger.Capture(ctx, ls); err != nil {
			return err
		}
		tokens = ls.HoldTokens
	}
	data := sessionEnded{
		TenantID: ls.TenantID.String(), Environment: ls.Environment, SessionID: ls.ID.String(), Simulator: ls.Simulator, Network: ls.Network, MSISDNHash: s.hashNumber(ls.MSISDN), Reason: string(ls.Engine.Reason),
		Steps: ls.Engine.Steps, Nodes: visited(ls), StartedAt: ls.StartedAt, EndedAt: ls.Engine.LastStepAt,
		TokensCharged: tokens, Charge: charge,
	}
	if ls.CodeID != uuid.Nil { // the simulator opens an app with no code (task 11.8)
		code, id := ls.Code, ls.CodeID.String()
		data.Code, data.CodeID = &code, &id
	}
	if ls.AppID != nil {
		id := ls.AppID.String()
		data.AppID = &id
	}
	if ls.Version > 0 {
		v := ls.Version
		data.Version = &v
	}
	env, err := events.New(ls.ID, EventSessionEnded, 1, ls.TenantID, data.EndedAt, "", data)
	if err != nil {
		return err
	}
	loc, err := time.LoadLocation(s.Pack.Timezone)
	if err != nil {
		return fmt.Errorf("ussd: the pack's timezone: %w", err)
	}
	err = s.Pool.WithTenantTx(ctx, ls.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		if ls.Held || ls.Simulator { // a simulator session in the sandbox's row (task 11.8)
			day := pgtype.Date{Time: ls.StartedAt.In(loc), Valid: true}
			day.Time = time.Date(day.Time.Year(), day.Time.Month(), day.Time.Day(), 0, 0, 0, 0, time.UTC)
			if err := store.New(tx).CountSession(ctx, store.CountSessionParams{TenantID: ls.TenantID, Environment: ls.Environment,
				Day: day, Network: ls.Network, Tokens: numeric(tokens)}); err != nil {
				return err
			}
		}
		return outbox.Write(ctx, tx, "ussd_session", ls.ID, env)
	})
	var pgErr *pgconn.PgError
	recorded := err == nil
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		err = nil // recorded before
	}
	if err != nil {
		return fmt.Errorf("ussd: recording the session: %w", err)
	}
	if recorded {
		s.Metrics.SessionEnded(ls.Environment, ls.Engine.Reason)
	}
	return s.Sessions.Done(ctx, ls.Gateway, ls.GatewaySessionID)
}

// Sweep ends the sessions past their network's timeout and records the
// ended ones not yet recorded, for every gateway the pack lists. It
// answers how many it recorded; an error leaves the rest for the next
// sweep.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	now := s.Clock.Now()
	recorded := 0
	var errs []error
	gateways := []string{SimulatorGateway} // the simulator's sessions too (task 11.8)
	for gateway := range s.Pack.USSD.Gateways {
		gateways = append(gateways, gateway)
	}
	for _, gateway := range gateways {
		due, err := s.Sessions.Due(ctx, gateway, now, sweepBatch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, id := range due {
			done, err := s.sweepOne(ctx, gateway, id, now)
			if err != nil {
				errs = append(errs, err)
			}
			if done {
				recorded++
			}
		}
	}
	return recorded, errors.Join(errs...)
}

func (s *Service) sweepOne(ctx context.Context, gateway, id string, now time.Time) (bool, error) {
	ls, err := s.Sessions.Get(ctx, gateway, id)
	if errors.Is(err, adapters.ErrNoSession) {
		s.log().Error("ussd: a session expired before it was recorded", "gateway", gateway)
		return false, s.Sessions.Done(ctx, gateway, id)
	}
	if err != nil {
		return false, err
	}
	net, _ := s.Pack.USSD.Network(ls.Network)
	if ls.Engine.State != domain.StateEnded {
		if !domain.Expired(ls.Engine, now, net.SessionTimeout) {
			return false, nil // stepped since it was listed
		}
		if ls.Engine, _, err = domain.Step(ls.Engine, domain.EventTimeout); err != nil {
			return false, err
		}
		ls.Engine.LastStepAt, ls.LastReply, ls.LastContinue = now, "", false
		if err := s.Sessions.Save(ctx, ls, s.Grace, now); err != nil {
			if errors.Is(err, adapters.ErrStale) {
				return false, nil // a step got there first
			}
			return false, err
		}
	}
	if err := s.finish(ctx, ls); err != nil {
		return false, err
	}
	return true, nil
}

// visited are the menu's nodes the session entered; none for other apps.
func visited(ls adapters.LiveSession) []string {
	if ls.Visited == nil {
		return []string{}
	}
	return ls.Visited
}

func (s *Service) hashNumber(msisdn string) string {
	m := hmac.New(sha256.New, s.NumberKey)
	m.Write([]byte(msisdn))
	return hex.EncodeToString(m.Sum(nil))
}

// numeric is a decimal string as a numeric; one that isn't is 0.
func numeric(v string) pgtype.Numeric {
	var n pgtype.Numeric
	if err := n.Scan(v); err != nil {
		return pgtype.Numeric{Int: zero(), Valid: true}
	}
	return n
}

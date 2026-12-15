// Package adapters holds ussd's adapters: live sessions in Redis, and
// (later tasks) the USSD gateway, clients' URLs and other services.
package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/cache"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/domain"
)

// LiveSession is a session in progress (data model §14). Nothing about
// it is in PostgreSQL; the number lives only here, for the session.
type LiveSession struct {
	ID               uuid.UUID `json:"id"`
	Gateway          string    `json:"gateway"`
	GatewaySessionID string    `json:"gateway_session_id"`
	TenantID         uuid.UUID `json:"tenant_id"`
	Environment      string    `json:"environment"`
	CodeID           uuid.UUID `json:"code_id"`
	// Code is as dialled, e.g. *309*12#.
	Code    string     `json:"code"`
	AppID   *uuid.UUID `json:"app_id,omitempty"`
	Version int        `json:"version,omitempty"` // the pinned menu version's number
	// VersionID is the pinned menu version's: the session runs it to its
	// end, whatever is published meanwhile (task 11.4).
	VersionID *uuid.UUID `json:"version_id,omitempty"`
	// Draft is a menu draft's graph, copied at the start (task 11.8): the
	// simulator runs a draft as it was when the session started.
	Draft json.RawMessage `json:"draft,omitempty"`
	// Simulator marks a session the simulator started (task 11.8);
	// Preview one of those running a live menu, which calls no URL and
	// leaves no record. CodeID is uuid.Nil for one opened by its app.
	Simulator bool           `json:"simulator,omitempty"`
	Preview   bool           `json:"preview,omitempty"`
	Network   string         `json:"network"`
	MSISDN    string         `json:"msisdn"`
	Engine    domain.Session `json:"engine"`
	// App is the app as the session started with it (task 11.5), so a
	// step reads no database; nil when the code had none.
	App *AppSnapshot `json:"app,omitempty"`
	// Node is the menu's current node; Inputs what the user has entered
	// at each node; Entered every input in order (a callback's text).
	Node    string            `json:"node,omitempty"`
	Inputs  map[string]string `json:"inputs"`
	Entered []string          `json:"entered,omitempty"`
	// Visited are the menu's nodes entered, in order (at most
	// MaxVisited), for the session's event.
	Visited []string `json:"visited,omitempty"`
	// Forward is set once a forward node has handed the session on.
	Forward *Forward `json:"forward,omitempty"`
	// GatewayText is the gateway's text at the last step answered, to
	// read the next step's input from.
	GatewayText string `json:"gateway_text,omitempty"`
	// Held is whether the session's hold was placed (or the sandbox
	// needed none): a held session is counted when it ends.
	Held    bool   `json:"held,omitempty"`
	HoldRef string `json:"hold_ref,omitempty"`
	// HoldTokens is the per-session rate held (task 11.7), a decimal,
	// captured at the end.
	HoldTokens string    `json:"hold_tokens,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	// LastStep, LastReply and LastContinue answer a gateway's repeat of
	// the step already answered.
	LastStep     int    `json:"last_step,omitempty"`
	LastReply    string `json:"last_reply,omitempty"`
	LastContinue bool   `json:"last_continue,omitempty"`
	// Rev is the stored revision; a save must come from the latest.
	Rev int64 `json:"rev"`
}

// MaxVisited caps the nodes a session's event lists.
const MaxVisited = 50

// Forward is where a forward node handed the session (task 11.4): its
// URLs, and Since, how many inputs were entered before it, so the
// forwarded app's text starts at the forward.
type Forward struct {
	Node        string `json:"node"`
	URL         string `json:"url"`
	FailoverURL string `json:"failover_url,omitempty"`
	Since       int    `json:"since"`
}

// AppSnapshot is what a session needs of its app.
type AppSnapshot struct {
	ID                 uuid.UUID `json:"id"`
	Environment        string    `json:"environment"`
	Mode               string    `json:"mode"`
	URL                string    `json:"url,omitempty"`
	FailoverURL        string    `json:"failover_url,omitempty"`
	DefaultMessage     string    `json:"default_message"`
	UnavailableMessage string    `json:"unavailable_message,omitempty"`
	// SecretSealed is a callback app's signing secret, still sealed.
	SecretSealed []byte `json:"secret_sealed,omitempty"`
}

var (
	// ErrNoSession: there's no live session (never started, or expired).
	ErrNoSession = errors.New("ussd: no live session")
	// ErrStale: the session changed since it was read.
	ErrStale = errors.New("ussd: the session changed since it was read")
)

// Sessions keeps live sessions, each indexed by when it's next due: a
// live session at its timeout, an ended one at once (to be recorded).
type Sessions interface {
	// Create stores s at revision 1, due at due, unless the gateway's
	// session already exists; it answers the stored session and whether
	// it created it.
	Create(ctx context.Context, s LiveSession, ttl time.Duration, due time.Time) (LiveSession, bool, error)
	Get(ctx context.Context, gateway, gatewaySessionID string) (LiveSession, error)
	// Save stores s at the next revision, for ttl and due at due, if the
	// stored one is still s.Rev; otherwise ErrStale (or ErrNoSession).
	Save(ctx context.Context, s LiveSession, ttl time.Duration, due time.Time) error
	// Due is up to limit of a gateway's sessions due by now, earliest
	// first.
	Due(ctx context.Context, gateway string, now time.Time, limit int) ([]string, error)
	// Done takes a session off the index.
	Done(ctx context.Context, gateway, gatewaySessionID string) error
}

// RedisSessions is Sessions in Redis: one JSON value per session.
type RedisSessions struct{ c *cache.Cache }

// NewRedisSessions keeps sessions in c.
func NewRedisSessions(c *cache.Cache) *RedisSessions { return &RedisSessions{c: c} }

var _ Sessions = (*RedisSessions)(nil)

func sessionKey(gateway, id string) string { return "ussd:session:{" + gateway + "}:" + id }

// dueKey is a gateway's index; it shares its sessions' hash tag, so a
// script may touch both on a cluster.
func dueKey(gateway string) string { return "ussd:sessions:due:{" + gateway + "}" }

// createScript: KEYS the session and the index; ARGV the value, the TTL
// in ms, the due time in ms and the gateway's session ID. Answers 1
// created, 0 already there.
var createScript = redis.NewScript(`
if not redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then return 0 end
redis.call('ZADD', KEYS[2], ARGV[3], ARGV[4])
return 1
`)

// Create implements Sessions.
func (r *RedisSessions) Create(ctx context.Context, s LiveSession, ttl time.Duration, due time.Time) (LiveSession, bool, error) {
	s.Rev = 1
	b, err := json.Marshal(s)
	if err != nil {
		return LiveSession{}, false, fmt.Errorf("ussd: encoding a session: %w", err)
	}
	ok, err := createScript.Run(ctx, r.c, []string{sessionKey(s.Gateway, s.GatewaySessionID), dueKey(s.Gateway)},
		b, ttl.Milliseconds(), due.UnixMilli(), s.GatewaySessionID).Int64()
	if err != nil {
		return LiveSession{}, false, fmt.Errorf("ussd: creating a session: %w", err)
	}
	if ok == 1 {
		return s, true, nil
	}
	existing, err := r.Get(ctx, s.Gateway, s.GatewaySessionID)
	return existing, false, err
}

// Get implements Sessions.
func (r *RedisSessions) Get(ctx context.Context, gateway, gatewaySessionID string) (LiveSession, error) {
	b, err := r.c.Get(ctx, sessionKey(gateway, gatewaySessionID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return LiveSession{}, ErrNoSession
	}
	if err != nil {
		return LiveSession{}, fmt.Errorf("ussd: reading a session: %w", err)
	}
	var s LiveSession
	if err := json.Unmarshal(b, &s); err != nil {
		return LiveSession{}, fmt.Errorf("ussd: decoding a session: %w", err)
	}
	return s, nil
}

// saveScript: KEYS the session and the index; ARGV the revision read,
// the new value (already at the next revision), the TTL in ms, the due
// time in ms and the gateway's session ID. Answers 1 saved, 0 stale, -1
// gone.
var saveScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then return -1 end
if cjson.decode(cur)['rev'] ~= tonumber(ARGV[1]) then return 0 end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
redis.call('ZADD', KEYS[2], ARGV[4], ARGV[5])
return 1
`)

// Save implements Sessions.
func (r *RedisSessions) Save(ctx context.Context, s LiveSession, ttl time.Duration, due time.Time) error {
	read := s.Rev
	s.Rev++
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("ussd: encoding a session: %w", err)
	}
	res, err := saveScript.Run(ctx, r.c, []string{sessionKey(s.Gateway, s.GatewaySessionID), dueKey(s.Gateway)},
		read, b, ttl.Milliseconds(), due.UnixMilli(), s.GatewaySessionID).Int64()
	if err != nil {
		return fmt.Errorf("ussd: saving a session: %w", err)
	}
	switch res {
	case 1:
		return nil
	case 0:
		return ErrStale
	default:
		return ErrNoSession
	}
}

// Due implements Sessions.
func (r *RedisSessions) Due(ctx context.Context, gateway string, now time.Time, limit int) ([]string, error) {
	ids, err := r.c.ZRangeArgs(ctx, redis.ZRangeArgs{Key: dueKey(gateway), Start: "-inf", Stop: now.UnixMilli(),
		ByScore: true, Count: int64(limit)}).Result()
	if err != nil {
		return nil, fmt.Errorf("ussd: reading due sessions: %w", err)
	}
	return ids, nil
}

// Done implements Sessions.
func (r *RedisSessions) Done(ctx context.Context, gateway, gatewaySessionID string) error {
	if err := r.c.ZRem(ctx, dueKey(gateway), gatewaySessionID).Err(); err != nil {
		return fmt.Errorf("ussd: taking a session off the index: %w", err)
	}
	return nil
}

// TTL is how long a session has left (tests and diagnostics).
func (r *RedisSessions) TTL(ctx context.Context, gateway, gatewaySessionID string) (time.Duration, error) {
	return r.c.PTTL(ctx, sessionKey(gateway, gatewaySessionID)).Result()
}

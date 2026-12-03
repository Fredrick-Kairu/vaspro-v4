package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"
	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/events"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/ids"
)

// Deprecation (ADR 0015, task 8.1). A deprecated operation in a
// service's spec carries deprecated: true, x-vaspro-deprecated-at (when
// it was announced) and x-vaspro-sunset (when it stops working), both
// dates. The gateway answers it as usual, with Deprecation (RFC 9745)
// and Sunset (RFC 8594) headers, and records the call with its caller so
// VASPRO can see who still uses it before the sunset.

// DeprecatedCall is one call to a deprecated operation.
type DeprecatedCall struct {
	OperationID  string
	Method       string
	Route        string // the spec's path template, never the raw path
	TenantID     string // the account, when known
	ClientID     string // the API client, for a token
	UserID       string // the dashboard user, for a session
	Environment  string // live or sandbox
	Replacement  string
	DeprecatedAt time.Time
	SunsetAt     time.Time
	CalledAt     time.Time
}

// DeprecationRecorder keeps a deprecated call. It must not block or fail
// the call: recording is best-effort.
type DeprecationRecorder interface {
	RecordDeprecatedCall(ctx context.Context, c DeprecatedCall)
}

// deprecation is an operation's dates.
type deprecation struct {
	at, sunset  time.Time
	replacement string
}

// deprecationOf reads an operation's deprecation; ok is false when it
// isn't deprecated.
func deprecationOf(op *openapi3.Operation) (deprecation, bool, error) {
	if op == nil || !op.Deprecated {
		return deprecation{}, false, nil
	}
	date := func(key string) (time.Time, error) {
		s, _ := op.Extensions[key].(string)
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("gateway: %s is deprecated but its %s is %q, not a date", op.OperationID, key, s)
		}
		return d, nil
	}
	at, err := date("x-vaspro-deprecated-at")
	if err != nil {
		return deprecation{}, false, err
	}
	sunset, err := date("x-vaspro-sunset")
	if err != nil {
		return deprecation{}, false, err
	}
	repl, _ := op.Extensions["x-vaspro-replacement"].(string)
	return deprecation{at: at, sunset: sunset, replacement: repl}, true, nil
}

// deprecated wraps a backend's proxy, after authentication, so the
// gateway's forwarded headers name the caller. rec may be nil.
func deprecated(routes []routers.Router, rec DeprecationRecorder, clk clock.Clock) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, rt := range routes {
				route, params, err := rt.FindRoute(r)
				if err != nil {
					continue
				}
				d, ok, err := deprecationOf(route.Operation)
				if err != nil || !ok {
					break
				}
				w.Header().Set("Deprecation", "@"+strconv.FormatInt(d.at.Unix(), 10))
				w.Header().Set("Sunset", d.sunset.UTC().Format(http.TimeFormat))
				if rec != nil {
					rec.RecordDeprecatedCall(r.Context(), callOf(r, route, params, d, clk.Now()))
				}
				break
			}
			next.ServeHTTP(w, r)
		})
	}
}

func callOf(r *http.Request, route *routers.Route, params map[string]string, d deprecation, now time.Time) DeprecatedCall {
	tenant := r.Header.Get("X-Vaspro-Tenant-Id")
	if tenant == "" {
		tenant = params["tenantId"]
	}
	if tenant == "" {
		tenant = params["id"]
	}
	env := r.Header.Get("X-Vaspro-Environment")
	if env == "" {
		env = "live" // a dashboard session is always live
	}
	return DeprecatedCall{
		OperationID: route.Operation.OperationID, Method: r.Method, Route: route.Path,
		TenantID: tenant, ClientID: r.Header.Get("X-Vaspro-Client-Id"), UserID: r.Header.Get("X-Vaspro-User-Id"),
		Environment: env, Replacement: d.replacement, DeprecatedAt: d.at, SunsetAt: d.sunset, CalledAt: now,
	}
}

// Notice is an active deprecation, for the portal's banner.
type Notice struct {
	OperationID  string `json:"operation_id"`
	Method       string `json:"method"`
	Path         string `json:"path"`
	Summary      string `json:"summary,omitempty"`
	Replacement  string `json:"replacement,omitempty"`
	DeprecatedAt string `json:"deprecated_at"`
	SunsetAt     string `json:"sunset_at"`
}

// noticesFrom is every deprecated operation in specs, soonest sunset
// first.
func noticesFrom(specs ...*openapi3.T) ([]Notice, error) {
	out := []Notice{}
	for _, spec := range specs {
		for path, item := range spec.Paths.Map() {
			for method, op := range item.Operations() {
				d, ok, err := deprecationOf(op)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				out = append(out, Notice{
					OperationID: op.OperationID, Method: strings.ToUpper(method), Path: path, Summary: op.Summary,
					Replacement: d.replacement, DeprecatedAt: d.at.Format(time.DateOnly), SunsetAt: d.sunset.Format(time.DateOnly),
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SunsetAt != out[j].SunsetAt {
			return out[i].SunsetAt < out[j].SunsetAt
		}
		return out[i].OperationID < out[j].OperationID
	})
	return out, nil
}

// noticesHandler answers GET /v1/notices.
func noticesHandler(notices []Notice) http.Handler {
	body, err := json.Marshal(map[string]any{"notices": notices})
	if err != nil {
		panic(err) // plain strings always encode
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
}

// Publisher is the bus, as the recorder uses it.
type Publisher interface {
	Publish(ctx context.Context, subject string, data []byte) error
}

// DeprecatedCallSubject is where the recorder publishes, on
// GATEWAY_EVENTS.
const DeprecatedCallSubject = "gateway.api.deprecated_call"

// BusRecorder publishes each deprecated call as an api.deprecated_call
// event. It queues up to a buffer and drops what doesn't fit, so a slow
// or absent bus never slows a call; Run publishes the queue.
type BusRecorder struct {
	pub     Publisher
	log     *slog.Logger
	queue   chan DeprecatedCall
	timeout time.Duration
}

// NewBusRecorder queues up to size calls for pub.
func NewBusRecorder(pub Publisher, logger *slog.Logger, size int) *BusRecorder {
	return &BusRecorder{pub: pub, log: logger, queue: make(chan DeprecatedCall, size), timeout: 5 * time.Second}
}

// RecordDeprecatedCall implements DeprecationRecorder.
func (b *BusRecorder) RecordDeprecatedCall(ctx context.Context, c DeprecatedCall) {
	select {
	case b.queue <- c:
	default:
		b.log.WarnContext(ctx, "gateway: deprecated call not recorded: the queue is full", "operation_id", c.OperationID)
	}
}

// Run publishes the queue until ctx ends.
func (b *BusRecorder) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-b.queue:
			if err := b.publish(ctx, c); err != nil {
				b.log.WarnContext(ctx, "gateway: deprecated call not recorded", "operation_id", c.OperationID, "error", err)
			}
		}
	}
}

func (b *BusRecorder) publish(ctx context.Context, c DeprecatedCall) error {
	data := map[string]any{
		"operation_id": c.OperationID, "method": c.Method, "route": c.Route, "environment": c.Environment,
		"deprecated_at": c.DeprecatedAt.Format(time.DateOnly), "sunset_at": c.SunsetAt.Format(time.DateOnly),
		"called_at": c.CalledAt.UTC(),
	}
	for k, v := range map[string]string{"tenant_id": c.TenantID, "client_id": c.ClientID, "user_id": c.UserID, "replacement": c.Replacement} {
		if v != "" {
			data[k] = v
		}
	}
	id, err := ids.New()
	if err != nil {
		return err
	}
	env, err := events.New(id, "api.deprecated_call", 1, tenantOrNil(c.TenantID), c.CalledAt, "", data)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.pub.Publish(ctx, DeprecatedCallSubject, raw)
}

// tenantOrNil is the event's tenant: the account if it's a UUID, else
// none.
func tenantOrNil(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil
	}
	return id
}

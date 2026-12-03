package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/getkin/kin-openapi/routers"
)

// statusRecorder captures the status code a handler writes, so audit
// logging can report it after the fact — net/http gives no other way
// to observe it from outside the handler.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

// audit logs one structured line per request — the gateway's own
// "every credential event is logged" (system design §3), scoped to
// what the gateway itself observes (it owns no outbox/schema to
// publish a real event through). client_id is only present once
// requireJWT has run; routes with no JWT (every production route
// today — see package doc) log without it.
//
// route is the OpenAPI path template (from spec), never the raw URL
// path: some paths carry a credential — the TOTP and passkey sign-in
// challenges — and a raw path would write it into every log line.
func audit(logger *slog.Logger, specs []routers.Router) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			note := &auditNote{}
			next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), auditNoteKey{}, note)))

			attrs := []slog.Attr{
				slog.String("route", routeTemplate(specs, r)),
				slog.String("method", r.Method),
				slog.Int("status", rec.status),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			}
			if ip, ok := callerIP(r); ok {
				attrs = append(attrs, slog.String("ip", ip.String()))
			}
			if note.clientID != "" {
				attrs = append(attrs, slog.String("client_id", note.clientID))
			}
			if note.via != "" {
				attrs = append(attrs, slog.String("via", note.via), slog.String("explorer_user_id", note.explorerUserID))
			}
			logger.LogAttrs(r.Context(), slog.LevelInfo, "gateway: request", attrs...)
		})
	}
}

// routeTemplate returns the OpenAPI path template r matches, or
// "unmatched" — never r.URL.Path, which may contain a credential.
func routeTemplate(specs []routers.Router, r *http.Request) string {
	for _, spec := range specs {
		if route, _, err := spec.FindRoute(r); err == nil {
			return route.Path
		}
	}
	return "unmatched"
}

// auditNote is what authentication learns for audit's line: it runs
// inside audit, on a copy of the request audit can't see, so it writes
// here.
type auditNote struct {
	clientID, via, explorerUserID string
}

type auditNoteKey struct{}

func noteFrom(ctx context.Context) *auditNote {
	n, _ := ctx.Value(auditNoteKey{}).(*auditNote)
	return n
}

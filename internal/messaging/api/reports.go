package api

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/problem"
)

// HeaderClientIP is the caller's address as the gateway saw it; the
// gateway replaces any copy a caller sends.
const HeaderClientIP = "X-Vaspro-Client-Ip"

// maxReportBody bounds a form-posted report.
const maxReportBody = 64 << 10

// receiveDeliveryReport serves GET and POST /v1/messaging/dlr/{source}/
// {token} (task 7.9). It's a plain handler, outside the strict server,
// so the query or body is stored exactly as received; no session or
// Idempotency-Key. A refused report is AUTH-4013 and stores nothing;
// anything else the engine sends is answered 200, unless storing it
// failed, when a 500 has the engine send it again.
func receiveDeliveryReport(a *app.Service, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params := r.URL.Query()
		raw := r.URL.RawQuery
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxReportBody+1))
			if err != nil || len(body) > maxReportBody {
				problem.Respond(w, r, problem.New(problem.VAL4008, "a delivery report is at most 64 KB"))
				return
			}
			if form, err := url.ParseQuery(string(body)); err == nil {
				for k, vs := range form {
					params[k] = append(params[k], vs...)
				}
			}
			if raw != "" {
				raw += "\n"
			}
			raw += string(body)
		}
		err := a.HandleDeliveryReport(r.Context(), app.InboundReport{
			Source: chi.URLParam(r, "source"), Token: chi.URLParam(r, "token"),
			ClientIP: r.Header.Get(HeaderClientIP), Params: params, Raw: raw,
		})
		switch {
		case err == nil:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("OK"))
		case errors.Is(err, app.ErrReportRefused):
			problem.Respond(w, r, problem.New(problem.AUTH4013, "the report isn't from the SMS engine"))
		case errors.Is(err, app.ErrNotFound):
			problem.Respond(w, r, problem.New(problem.VAL4003, "no such report source"))
		default:
			if logger == nil {
				logger = slog.Default()
			}
			logger.ErrorContext(r.Context(), "messaging: storing a delivery report", "error", err)
			problem.Respond(w, r, problem.New(problem.SYS9000, "An unexpected error occurred."))
		}
	}
}

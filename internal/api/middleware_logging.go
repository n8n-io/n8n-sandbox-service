// This file sets the trace context of each non-probe request and logs one event
// when its handler returns. It keeps signed URL signatures out of the log.

package api

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/volumestore"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

// LoggingMiddleware establishes the request's trace context and emits one
// canonical event per request when it finishes.
//
// It runs outermost so that rejected requests are logged too, which means the
// contexts that later middleware and handlers derive are invisible here. They
// contribute fields through the *obs.Fields pointer instead.
func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if publicPaths.Public(request) {
			next.ServeHTTP(writer, request)
			return
		}
		traceparent := obs.EnsureTraceparent(request.Header.Get(obs.HeaderTraceparent))
		ctx, fields := obs.WithFields(obs.WithTraceparent(request.Context(), traceparent))
		request = request.WithContext(ctx)

		start := time.Now()
		sw := &statusWriter{ResponseWriter: writer, status: 200}
		next.ServeHTTP(sw, request)

		attrs := []any{
			"trace_id", obs.TraceIDOf(traceparent),
			"method", request.Method,
			"path", request.URL.Path,
			"query", redactSignature(request.URL.RawQuery),
			"status", sw.status,
			"duration_ms", time.Since(start).Milliseconds(),
		}
		slog.Info("request", append(attrs, fields.Attrs()...)...)
	})
}

// redactSignature replaces a query that carries a signed URL's signature, on
// any path, with a constant: another parameter's name or value could repeat
// the signature, and the request may never have reached its route. It also
// takes ";" as a separator and ignores spaces around a name, as a client might.
func redactSignature(rawQuery string) string {
	params := strings.FieldsFunc(rawQuery, func(char rune) bool { return char == '&' || char == ';' })
	for _, param := range params {
		name, _, _ := strings.Cut(param, "=")
		if decoded, err := url.QueryUnescape(name); err == nil && strings.TrimSpace(decoded) == volumestore.SignatureParam {
			return "REDACTED"
		}
	}
	return rawQuery
}

// statusWriter wraps http.ResponseWriter to capture the status code for logging.
// It defaults to 200 so that handlers that call Write without WriteHeader are recorded correctly.
type statusWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader captures the status code before delegating to the wrapped ResponseWriter.
func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

// Unwrap returns the underlying ResponseWriter so that middleware-aware helpers
// (e.g. http.ResponseController) can reach the original writer.
func (sw *statusWriter) Unwrap() http.ResponseWriter {
	return sw.ResponseWriter
}

// Flush implements http.Flusher by delegating to the wrapped ResponseWriter if it supports flushing.
func (sw *statusWriter) Flush() {
	if flusher, ok := sw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

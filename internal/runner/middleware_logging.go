// This file sets the trace context of each non-probe request from its
// traceparent header, and logs one line when its handler returns.

package runner

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/obs"
)

// LoggingMiddleware establishes the request's trace context from the header the
// API forwards, so lifecycle events emitted deeper in the runner carry the same
// trace id, and logs one line per request.
func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if publicPaths.Public(request) {
			next.ServeHTTP(writer, request)
			return
		}
		traceparent := obs.EnsureTraceparent(request.Header.Get(obs.HeaderTraceparent))
		request = request.WithContext(obs.WithTraceparent(request.Context(), traceparent))

		start := time.Now()
		next.ServeHTTP(writer, request)
		slog.Info("request",
			"trace_id", obs.TraceIDOf(traceparent),
			"method", request.Method,
			"path", request.URL.Path,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

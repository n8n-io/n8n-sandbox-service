// This file counts and times each HTTP request for the metrics recorders of the
// API and the runner.

package metrics

import (
	"net/http"
	"strings"
	"time"
)

// HTTPObserver is the slice of the recorder API that the HTTP middleware needs.
// Both *APIRecorder and *RunnerRecorder satisfy it.
type HTTPObserver interface {
	ObserveHTTP(route, method string, status int, dur time.Duration)
	AddHTTPInFlight(delta float64)
}

// HTTPMiddleware wraps next, counting each request while it is in progress and
// recording its route pattern, method, status, and duration to obs.
//
// The route label is http.Request.Pattern, which ServeMux sets on the request
// while routing, so it is read after next.ServeHTTP returns. The method prefix
// is stripped; unmatched requests are labelled "unmatched" to bound cardinality.
// The method label is bounded the same way by methodLabel.
// Observation is deferred so panicking handlers are recorded too.
func HTTPMiddleware(obs HTTPObserver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			sw := &statusRecorder{ResponseWriter: writer, status: http.StatusOK}
			start := time.Now()
			obs.AddHTTPInFlight(1)
			defer func() {
				obs.AddHTTPInFlight(-1)
				obs.ObserveHTTP(routeFromPattern(request.Pattern), methodLabel(request.Method), sw.status, time.Since(start))
			}()
			next.ServeHTTP(sw, request)
		})
	}
}

// methodLabel maps any method outside the standard set to "other". net/http
// accepts any token as a method, so the raw value would be caller-chosen.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "other"
}

// routeFromPattern strips the "METHOD " prefix from a ServeMux pattern.
func routeFromPattern(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if separatorIndex := strings.Index(pattern, " "); separatorIndex > 0 {
		return pattern[separatorIndex+1:]
	}
	return pattern
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

// WriteHeader latches the first status code seen. Per the http.ResponseWriter
// contract, only the first WriteHeader call is honored on the wire; subsequent
// calls are logged by net/http and ignored. Recording the first call keeps the
// metric aligned with what the client actually receives.
func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) Flush() {
	if flusher, ok := s.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

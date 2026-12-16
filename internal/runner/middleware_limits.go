// Limit how many requests each sandbox can have in progress at the same time,
// on the routes it wraps. Execution and task deletes have a cap of their own.

package runner

import (
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// limitRetryAfter is the Retry-After sent with every limit response. A slot
// frees as soon as any request in progress finishes, so there is no point in
// asking a client to wait longer.
const limitRetryAfter = "1"

// maxExecutionDeletesPerSandbox caps a sandbox's execution and task DELETEs in
// progress. They are counted apart from its other requests, so work can still
// be cancelled when the sandbox's limit is full. Bounded, because a DELETE to a
// stalled daemon holds its slot for up to deleteExecutionTimeout.
const maxExecutionDeletesPerSandbox = 4

// sandboxLimit wraps a sandbox route in a per-sandbox cap held in limiter. It is
// exact across API replicas, since every request for a sandbox lands on the
// runner hosting it. The slot is taken before the handler can wake a stopped
// sandbox, so a refused request never costs a wake.
func sandboxLimit(limiter *limits.KeyedLimiter, rec *metrics.RunnerRecorder) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			id := request.PathValue("id")
			if !isValidID(id) {
				writeError(writer, http.StatusBadRequest, "invalid sandbox id")
				return
			}
			if !limiter.TryAcquire(id) {
				rec.ObserveRequestLimited(metrics.LimitSandbox)
				writeSandboxRequestLimit(writer)
				return
			}
			defer limiter.Release(id)
			next(writer, request)
		}
	}
}

// writeSandboxRequestLimit refuses a request over the per-sandbox cap. The API
// passes the body through untouched, so, like writeSandboxRestarted's, it
// carries a reason rather than the API's integer code.
func writeSandboxRequestLimit(writer http.ResponseWriter) {
	writer.Header().Set("Retry-After", limitRetryAfter)
	writeJSON(writer, http.StatusTooManyRequests, map[string]string{
		"error":  "too many requests in progress for this sandbox",
		"reason": "sandbox_request_limit",
	})
}

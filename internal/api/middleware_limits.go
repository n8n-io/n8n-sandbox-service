// Limit how many requests one tenant can have in progress at the same time on
// this replica, on the routes it wraps. Only requests with a tenant key count.
// Execution and task deletes have a cap of their own.

package api

import (
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// reasonTenantRequestLimit tells a 429 from the per-tenant cap apart from the
// runner's per-sandbox one, which passes through with a reason of its own.
const reasonTenantRequestLimit = "tenant_request_limit"

// limitRetryAfter is the Retry-After sent with every limit response. A slot
// frees as soon as any request in progress finishes, so there is no point in
// asking a client to wait longer.
const limitRetryAfter = "1"

// maxExecutionDeletesPerTenant caps a tenant's execution and task DELETEs in progress
// on this replica. They are counted apart from its other requests, so it can
// still cancel work when its limit is full. Bounded, because a DELETE to a
// stalled daemon holds its slot too.
const maxExecutionDeletesPerTenant = 16

// tenantLimit wraps a route in a per-tenant cap held in limiter, counted per
// replica. Only tenant keys count: an admin key is the operator's own and a
// self-hosted deployment may use nothing else.
//
// The slot is taken before the sandbox lookup and keyed on the caller's own
// tenant, so a 429 says nothing about a sandbox the caller may not see.
func tenantLimit(limiter *limits.KeyedLimiter, rec *metrics.APIRecorder) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			id, ok := authFromContext(request.Context())
			if !ok || id.Role != roleTenant {
				next(writer, request)
				return
			}
			if !limiter.TryAcquire(id.TenantID) {
				rec.ObserveRequestLimited(metrics.LimitTenant)
				writer.Header().Set("Retry-After", limitRetryAfter)
				writeErrorReason(writer, http.StatusTooManyRequests, "too many requests in progress for this tenant", reasonTenantRequestLimit)
				return
			}
			defer limiter.Release(id.TenantID)
			next(writer, request)
		}
	}
}

// This file adds the CORS headers to each response and answers preflight
// requests.

package api

import (
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

// CORSMiddleware allows all origins.
func CORSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Access-Control-Allow-Origin", "*")
		writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Api-Key")
		// Response headers are hidden from browser JavaScript unless exposed, and a
		// client that cannot read these cannot tell a restarted sandbox from any
		// other 409, or how long to back off after a 429 or 503.
		writer.Header().Set("Access-Control-Expose-Headers", sandboxproxy.SandboxRestartedHeader+", Retry-After")

		if request.Method == http.MethodOptions {
			writer.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(writer, request)
	})
}

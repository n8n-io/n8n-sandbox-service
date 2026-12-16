// This file requires a client certificate and a valid API key on each request
// to the runner, except for the health and metrics probes.

package runner

import (
	"crypto/subtle"
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/grpctls"
	"github.com/n8n-io/sandbox-service/internal/probes"
)

// publicPaths skip auth and the access log.
var publicPaths = probes.New("/healthz", "/livez", "/readyz", "/metrics")

// AuthMiddleware requires a client certificate signed by the configured CA, and
// a valid API key.
//
// The listener negotiates TLS with VerifyClientCertIfGiven, so a peer that sent
// no certificate still completes the handshake and reaches here; requiring one
// is this middleware's job. GET and HEAD on the health endpoints are always
// allowed through, since probes cannot present a certificate; /metrics is also
// unauthenticated when it's mounted (operators are expected to firewall the
// port).
func AuthMiddleware(apiKeys map[string]struct{}) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if publicPaths.Public(request) {
				next.ServeHTTP(writer, request)
				return
			}

			if request.TLS == nil || len(request.TLS.PeerCertificates) == 0 {
				writeError(writer, http.StatusUnauthorized, "client certificate required")
				return
			}

			apiKey := request.Header.Get("X-Api-Key")
			if apiKey == "" {
				writeError(writer, http.StatusUnauthorized, "missing API key")
				return
			}
			if !constantTimeContains(apiKeys, apiKey) {
				writeError(writer, http.StatusUnauthorized, "invalid API key")
				return
			}
			grpctls.NotePeer(request.TLS.PeerCertificates[0])
			next.ServeHTTP(writer, request)
		})
	}
}

// constantTimeContains checks if key exists in the allowed set using constant-time comparison.
func constantTimeContains(allowed map[string]struct{}, key string) bool {
	for allowedKey := range allowed {
		if subtle.ConstantTimeCompare([]byte(allowedKey), []byte(key)) == 1 {
			return true
		}
	}
	return false
}

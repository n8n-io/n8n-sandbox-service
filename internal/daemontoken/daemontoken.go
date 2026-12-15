// Package daemontoken is the optional bearer token that a sandbox daemon
// requires on every request. Both daemons share it.
package daemontoken

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/envvar"
)

// EnvName is the variable that holds the token.
const EnvName = "SANDBOX_DAEMON_TOKEN"

// TakeFromEnv returns the trimmed token, "" when it is unset or blank, and
// removes the variable so that no process the daemon starts inherits it.
func TakeFromEnv() string {
	token := envvar.Get(EnvName)
	_ = os.Unsetenv(EnvName)
	return token
}

// IsAuthorized reports whether request carries token as a bearer token. The
// scheme is case-insensitive and spaces may precede the token. An
// empty token accepts every request.
func IsAuthorized(request *http.Request, token string) bool {
	if token == "" {
		return true
	}
	scheme, presented, found := strings.Cut(request.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	presented = strings.TrimLeft(presented, " ")
	// Hashing first keeps the comparison time independent of the token length.
	presentedHash, tokenHash := sha256.Sum256([]byte(presented)), sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(presentedHash[:], tokenHash[:]) == 1
}

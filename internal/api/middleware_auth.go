// Authenticate API requests by API key, except for the health and metrics
// probes. Find the role of the key and confine the provisioner, scaler and
// volume publisher keys to their routes.

package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"path"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/obs"
	"github.com/n8n-io/sandbox-service/internal/probes"
)

type authRole string

const (
	roleAdmin authRole = "admin"
	// roleProvisioner: tenant create, limit update and delete only. See
	// docs/security-model.md, "Provisioner keys".
	roleProvisioner authRole = "provisioner"
	roleScaler      authRole = "scaler"
	// roleVolumePublisher: shared volumes only. See docs/security-model.md,
	// "Volume publisher keys".
	roleVolumePublisher authRole = "volume_publisher"
	roleTenant          authRole = "tenant"
)

const sharedVolumesPath = "/shared-volumes"

// volumePublisherMayCall reports whether a volume publisher key may call
// urlPath. It refuses an unclean path, so that a path such as
// /shared-volumes/../sandboxes does not pass the prefix check.
func volumePublisherMayCall(urlPath string) bool {
	if path.Clean(urlPath) != urlPath {
		return false
	}
	return urlPath == sharedVolumesPath || strings.HasPrefix(urlPath, sharedVolumesPath+"/")
}

// provisionerPathPrefix confines provisioner keys; the handlers under it other
// than tenant create, limit update and delete require admin.
const provisionerPathPrefix = "/admin/tenants"

// scalerMayCall reports whether a scaler key may call urlPath. A * matches one
// path segment.
func scalerMayCall(urlPath string) bool {
	for _, pattern := range []string{
		"/admin/runners",
		"/admin/runners/*/cordon",
	} {
		if ok, _ := path.Match(pattern, urlPath); ok {
			return true
		}
	}
	return false
}

// publicPaths skip auth and the access log.
var publicPaths = probes.New("/healthz", "/metrics")

type authIdentity struct {
	Role     authRole
	TenantID string
}

type authContextKey struct{}

func withAuthIdentity(ctx context.Context, id authIdentity) context.Context {
	return context.WithValue(ctx, authContextKey{}, id)
}

func authFromContext(ctx context.Context) (authIdentity, bool) {
	id, ok := ctx.Value(authContextKey{}).(authIdentity)
	return id, ok
}

// apiKeyStore looks up tenant API keys.
type apiKeyStore interface {
	ListActiveAPIKeysByPrefix(prefix string) ([]*store.APIKey, error)
}

func hashAPIKey(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func apiKeyPrefix(plaintext string) string {
	// Keys look like sbk_<8hex>_<secret>; fall back to first 8 chars.
	const marker = "sbk_"
	if len(plaintext) >= 12 && plaintext[:4] == marker {
		return plaintext[4:12]
	}
	if len(plaintext) >= 8 {
		return plaintext[:8]
	}
	return plaintext
}

// AuthMiddleware checks X-Api-Key against env admin keys, then env provisioner
// keys, then env scaler keys, then env volume publisher keys, then DB-backed
// tenant keys, whose lookups keyCache remembers. GET and HEAD on /healthz and
// /metrics are always allowed through.
func AuthMiddleware(adminKeys, provisionerKeys, scalerKeys, volumePublisherKeys map[string]struct{}, keyStore apiKeyStore, keyCache *apiKeyCache) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if publicPaths.Public(request) {
				next.ServeHTTP(writer, request)
				return
			}

			key := request.Header.Get("X-Api-Key")
			if key == "" {
				writeError(writer, http.StatusUnauthorized, "missing X-Api-Key header")
				return
			}

			if constantTimeContains(adminKeys, key) {
				next.ServeHTTP(writer, request.WithContext(withAuthIdentity(request.Context(), authIdentity{Role: roleAdmin})))
				return
			}

			if constantTimeContains(provisionerKeys, key) {
				if !strings.HasPrefix(request.URL.Path, provisionerPathPrefix) {
					writeError(writer, http.StatusForbidden, "provisioner API key may only manage tenants")
					return
				}
				next.ServeHTTP(writer, request.WithContext(withAuthIdentity(request.Context(), authIdentity{Role: roleProvisioner})))
				return
			}

			if constantTimeContains(scalerKeys, key) {
				if !scalerMayCall(request.URL.Path) {
					writeError(writer, http.StatusForbidden, "scaler API key may only list and cordon runners")
					return
				}
				next.ServeHTTP(writer, request.WithContext(withAuthIdentity(request.Context(), authIdentity{Role: roleScaler})))
				return
			}

			if constantTimeContains(volumePublisherKeys, key) {
				if !volumePublisherMayCall(request.URL.Path) {
					writeError(writer, http.StatusForbidden, "volume publisher API key may only manage shared volumes")
					return
				}
				next.ServeHTTP(writer, request.WithContext(withAuthIdentity(request.Context(), authIdentity{Role: roleVolumePublisher})))
				return
			}

			keyHash := hashAPIKey(key)
			tenantID, err := keyCache.lookup(keyHash, func() (string, error) {
				return lookupTenantKey(keyStore, key, keyHash)
			})
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "auth lookup failed", err)
				return
			}
			if tenantID != "" {
				obs.FieldsFrom(request.Context()).Add("tenant_id", tenantID)
				next.ServeHTTP(writer, request.WithContext(withAuthIdentity(request.Context(), authIdentity{
					Role:     roleTenant,
					TenantID: tenantID,
				})))
				return
			}

			writeError(writer, http.StatusUnauthorized, "invalid API key")
		})
	}
}

// lookupTenantKey returns the tenant of the active key whose hash is keyHash,
// or "" when there is none.
func lookupTenantKey(keyStore apiKeyStore, key, keyHash string) (string, error) {
	candidates, err := keyStore.ListActiveAPIKeysByPrefix(apiKeyPrefix(key))
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		if subtle.ConstantTimeCompare([]byte(candidate.KeyHash), []byte(keyHash)) == 1 {
			return candidate.TenantID, nil
		}
	}
	return "", nil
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

func requireAdmin(writer http.ResponseWriter, request *http.Request) bool {
	id, ok := authFromContext(request.Context())
	if !ok || id.Role != roleAdmin {
		writeError(writer, http.StatusForbidden, "admin API key required")
		return false
	}
	return true
}

// requireAdminOrProvisioner gates the three tenant routes a provisioner may call.
// Returns the caller's role so the handler can apply provisioner-only limits.
func requireAdminOrProvisioner(writer http.ResponseWriter, request *http.Request) (authRole, bool) {
	id, ok := authFromContext(request.Context())
	if !ok || (id.Role != roleAdmin && id.Role != roleProvisioner) {
		writeError(writer, http.StatusForbidden, "admin or provisioner API key required")
		return "", false
	}
	return id.Role, true
}

func requireAdminOrScaler(writer http.ResponseWriter, request *http.Request) bool {
	id, ok := authFromContext(request.Context())
	if !ok || (id.Role != roleAdmin && id.Role != roleScaler) {
		writeError(writer, http.StatusForbidden, "admin or scaler API key required")
		return false
	}
	return true
}

// canAccessSandbox reports whether the caller may see/mutate the sandbox.
// Unknown identity is denied. Admin may access any; tenants only their own.
func canAccessSandbox(request *http.Request, rec *store.SandboxRecord) bool {
	id, ok := authFromContext(request.Context())
	if !ok {
		return false
	}
	if id.Role == roleAdmin {
		return true
	}
	return id.Role == roleTenant && !store.IsAdminTenantID(rec.TenantID) && rec.TenantID == id.TenantID
}

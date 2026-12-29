// Serve the routes that manage tenants and their API keys. An admin key can
// call all of them. A provisioner key can call only the tenant create, limit
// update and delete.

package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
)

// tenantStore is the store of the tenant admin routes.
type tenantStore interface {
	CreateTenant(tenant *store.Tenant) error
	CreateTenantWithAPIKey(tenant *store.Tenant, apiKey *store.APIKey) error
	GetTenant(id string) (*store.Tenant, error)
	ListTenants() ([]*store.Tenant, error)
	UpdateTenantLimits(id string, maxSandboxes int) error
	DeleteTenant(id string) error
	CreateAPIKey(apiKey *store.APIKey) error
	GetAPIKey(id string) (*store.APIKey, error)
	ListAPIKeysByTenant(tenantID string) ([]*store.APIKey, error)
	RevokeAPIKey(id string) error
}

type createTenantRequest struct {
	Name         string `json:"name"`
	ExternalRef  string `json:"external_ref"`
	MaxSandboxes *int   `json:"max_sandboxes"`
	CreateKey    *bool  `json:"create_key"` // default true
}

// updateTenantRequest holds the limits PATCH may change; every field is optional
// but at least one must be set.
type updateTenantRequest struct {
	MaxSandboxes *int `json:"max_sandboxes"`
}

type tenantResponse struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ExternalRef  string `json:"external_ref"`
	MaxSandboxes int    `json:"max_sandboxes"`
	CreatedAt    int64  `json:"created_at"`
}

type apiKeyResponse struct {
	ID        string `json:"id"`
	TenantID  string `json:"tenant_id"`
	Prefix    string `json:"prefix"`
	CreatedAt int64  `json:"created_at"`
	RevokedAt int64  `json:"revoked_at,omitempty"`
	APIKey    string `json:"api_key,omitempty"` // plaintext only on create
}

type createTenantResponse struct {
	Tenant tenantResponse  `json:"tenant"`
	Key    *apiKeyResponse `json:"key,omitempty"`
}

func tenantToResponse(tenant *store.Tenant) tenantResponse {
	return tenantResponse{
		ID:           tenant.ID,
		Name:         tenant.Name,
		ExternalRef:  tenant.ExternalRef,
		MaxSandboxes: tenant.MaxSandboxes,
		CreatedAt:    tenant.CreatedAt,
	}
}

func apiKeyToResponse(apiKey *store.APIKey, plaintext string) apiKeyResponse {
	resp := apiKeyResponse{
		ID:        apiKey.ID,
		TenantID:  apiKey.TenantID,
		Prefix:    apiKey.Prefix,
		CreatedAt: apiKey.CreatedAt,
		RevokedAt: apiKey.RevokedAt,
	}
	if plaintext != "" {
		resp.APIKey = plaintext
	}
	return resp
}

// maxSandboxesError returns why the caller may not set maxSandboxes, or "" when it may.
// Only admin keys may set unlimited (0) or more than the default.
func maxSandboxesError(role authRole, maxSandboxes int, cfg *config.APIConfig) string {
	if maxSandboxes < 0 || maxSandboxes > math.MaxInt32 {
		return "max_sandboxes must be between 0 and 2147483647"
	}
	if role != roleAdmin && (maxSandboxes < 1 || maxSandboxes > cfg.DefaultMaxSandboxes) {
		return "max_sandboxes must be between 1 and " + strconv.Itoa(cfg.DefaultMaxSandboxes) + " for a provisioner key"
	}
	return ""
}

func handleListTenants(tenantRecords tenantStore) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		tenants, err := tenantRecords.ListTenants()
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to list tenants", err)
			return
		}
		resp := make([]tenantResponse, 0, len(tenants))
		for _, tenant := range tenants {
			resp = append(resp, tenantToResponse(tenant))
		}
		writeJSON(writer, http.StatusOK, resp)
	}
}

func handleCreateTenant(tenantRecords tenantStore, cfg *config.APIConfig) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		role, ok := requireAdminOrProvisioner(writer, request)
		if !ok {
			return
		}
		var req createTenantRequest
		if request.Body != nil && request.ContentLength != 0 {
			dec := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeError(writer, http.StatusBadRequest, "invalid JSON body")
				return
			}
			if _, err := dec.Token(); err != io.EOF {
				writeError(writer, http.StatusBadRequest, "invalid JSON body")
				return
			}
		}
		maxSandboxes := cfg.DefaultMaxSandboxes
		if req.MaxSandboxes != nil {
			if msg := maxSandboxesError(role, *req.MaxSandboxes, cfg); msg != "" {
				writeError(writer, http.StatusBadRequest, msg)
				return
			}
			maxSandboxes = *req.MaxSandboxes
		}
		createKey := true
		if req.CreateKey != nil {
			createKey = *req.CreateKey
		}

		now := time.Now().Unix()
		tenant := &store.Tenant{
			ID:           uuid.New().String(),
			Name:         req.Name,
			ExternalRef:  req.ExternalRef,
			MaxSandboxes: maxSandboxes,
			CreatedAt:    now,
		}

		resp := createTenantResponse{Tenant: tenantToResponse(tenant)}
		if createKey {
			apiKey, plaintext, err := newAPIKey(tenant.ID)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to create api key", err)
				return
			}
			if err := tenantRecords.CreateTenantWithAPIKey(tenant, apiKey); err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to create tenant", err)
				return
			}
			keyResp := apiKeyToResponse(apiKey, plaintext)
			resp.Key = &keyResp
		} else if err := tenantRecords.CreateTenant(tenant); err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to create tenant", err)
			return
		}
		writeJSON(writer, http.StatusCreated, resp)
	}
}

func handleGetTenant(tenantRecords tenantStore) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid tenant id")
			return
		}
		tenant, err := tenantRecords.GetTenant(id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
			return
		}
		if tenant == nil {
			writeError(writer, http.StatusNotFound, "tenant not found")
			return
		}
		writeJSON(writer, http.StatusOK, tenantToResponse(tenant))
	}
}

// handleUpdateTenant changes a tenant's limits and never touches its sandboxes:
// a tenant above a lowered max_sandboxes keeps them and cannot create more until
// it is below the limit again. Provisioner keys get the same bounds as on create.
func handleUpdateTenant(tenantRecords tenantStore, cfg *config.APIConfig) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		role, ok := requireAdminOrProvisioner(writer, request)
		if !ok {
			return
		}
		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid tenant id")
			return
		}
		var req updateTenantRequest
		dec := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if _, err := dec.Token(); err != io.EOF {
			writeError(writer, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.MaxSandboxes == nil {
			writeError(writer, http.StatusBadRequest, "max_sandboxes is required")
			return
		}
		if msg := maxSandboxesError(role, *req.MaxSandboxes, cfg); msg != "" {
			writeError(writer, http.StatusBadRequest, msg)
			return
		}

		tenant, err := tenantRecords.GetTenant(id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
			return
		}
		if tenant == nil {
			writeError(writer, http.StatusNotFound, "tenant not found")
			return
		}
		if err := tenantRecords.UpdateTenantLimits(id, *req.MaxSandboxes); err != nil {
			if errors.Is(err, store.ErrTenantNotFound) {
				writeError(writer, http.StatusNotFound, "tenant not found")
				return
			}
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to update the tenant", err)
			return
		}
		slog.InfoContext(request.Context(), "tenant limits updated",
			"tenant_id", id,
			"role", string(role),
			"old_max_sandboxes", tenant.MaxSandboxes,
			"max_sandboxes", *req.MaxSandboxes,
		)
		tenant.MaxSandboxes = *req.MaxSandboxes
		writeJSON(writer, http.StatusOK, tenantToResponse(tenant))
	}
}

// handleDeleteTenant is safe for provisioners because of the 409 below.
func handleDeleteTenant(tenantRecords tenantStore, keyCache *apiKeyCache) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if _, ok := requireAdminOrProvisioner(writer, request); !ok {
			return
		}
		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid tenant id")
			return
		}
		tenant, err := tenantRecords.GetTenant(id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
			return
		}
		if tenant == nil {
			// Deleted on another replica, maybe: this one may still remember its keys.
			keyCache.invalidateTenant(id)
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		err = tenantRecords.DeleteTenant(id)
		// Even on an error: the delete may have committed anyway.
		keyCache.invalidateTenant(id)
		if err != nil {
			if errors.Is(err, store.ErrTenantHasSandboxes) {
				writeError(writer, http.StatusConflict, "tenant has sandboxes; delete them first")
				return
			}
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to delete the tenant", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}

func handleListTenantKeys(tenantRecords tenantStore) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		tenantID := request.PathValue("id")
		if !isValidUUID(tenantID) {
			writeError(writer, http.StatusBadRequest, "invalid tenant id")
			return
		}
		tenant, err := tenantRecords.GetTenant(tenantID)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
			return
		}
		if tenant == nil {
			writeError(writer, http.StatusNotFound, "tenant not found")
			return
		}
		keys, err := tenantRecords.ListAPIKeysByTenant(tenantID)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to list api keys", err)
			return
		}
		resp := make([]apiKeyResponse, 0, len(keys))
		for _, apiKey := range keys {
			resp = append(resp, apiKeyToResponse(apiKey, ""))
		}
		writeJSON(writer, http.StatusOK, resp)
	}
}

func handleCreateTenantKey(tenantRecords tenantStore) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		tenantID := request.PathValue("id")
		if !isValidUUID(tenantID) {
			writeError(writer, http.StatusBadRequest, "invalid tenant id")
			return
		}
		tenant, err := tenantRecords.GetTenant(tenantID)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
			return
		}
		if tenant == nil {
			writeError(writer, http.StatusNotFound, "tenant not found")
			return
		}
		keyResp, err := mintAPIKey(tenantRecords, tenantID)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to create api key", err)
			return
		}
		writeJSON(writer, http.StatusCreated, keyResp)
	}
}

func handleRevokeTenantKey(tenantRecords tenantStore, keyCache *apiKeyCache) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		tenantID := request.PathValue("id")
		keyID := request.PathValue("keyId")
		if !isValidUUID(tenantID) || !isValidUUID(keyID) {
			writeError(writer, http.StatusBadRequest, "invalid id")
			return
		}
		apiKey, err := tenantRecords.GetAPIKey(keyID)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the api key", err)
			return
		}
		if apiKey == nil || apiKey.TenantID != tenantID {
			writeError(writer, http.StatusNotFound, "api key not found")
			return
		}
		err = tenantRecords.RevokeAPIKey(keyID)
		// Even on an error: the revoke may have committed anyway.
		keyCache.invalidate(apiKey.KeyHash)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to revoke the api key", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}

func newAPIKey(tenantID string) (*store.APIKey, string, error) {
	prefixBytes := make([]byte, 4)
	secretBytes := make([]byte, 24)
	if _, err := rand.Read(prefixBytes); err != nil {
		return nil, "", err
	}
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, "", err
	}
	prefix := hex.EncodeToString(prefixBytes)
	plaintext := "sbk_" + prefix + "_" + hex.EncodeToString(secretBytes)
	apiKey := &store.APIKey{
		ID:        uuid.New().String(),
		TenantID:  tenantID,
		KeyHash:   hashAPIKey(plaintext),
		Prefix:    prefix,
		CreatedAt: time.Now().Unix(),
	}
	return apiKey, plaintext, nil
}

func mintAPIKey(tenantRecords tenantStore, tenantID string) (*apiKeyResponse, error) {
	apiKey, plaintext, err := newAPIKey(tenantID)
	if err != nil {
		return nil, err
	}
	if err := tenantRecords.CreateAPIKey(apiKey); err != nil {
		return nil, err
	}
	resp := apiKeyToResponse(apiKey, plaintext)
	return &resp, nil
}

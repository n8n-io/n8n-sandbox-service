package api

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

const (
	provAdminKey = "admin-key"
	provKey      = "provisioner-key"
	provMaxDflt  = 50
)

func newProvisionerGateway(t *testing.T) (http.Handler, store.SandboxStore) {
	t.Helper()
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })

	router, err := NewGatewayRouter(sqlite, withRunnerTLS(&config.APIConfig{
		APIKeys:             map[string]struct{}{provAdminKey: {}},
		ProvisionerKeys:     map[string]struct{}{provKey: {}},
		RunnerAPIKey:        "runner-key",
		MaxFileBytes:        1024,
		DefaultMaxSandboxes: provMaxDflt,
	}), registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, sqlite
}

func doJSON(t *testing.T, router http.Handler, method, path, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	var req *http.Request
	if rdr != nil {
		req = httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("X-Api-Key", apiKey)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func provisionerCreateTenant(t *testing.T, router http.Handler, body string) createTenantResponse {
	t.Helper()
	rr := doJSON(t, router, http.MethodPost, "/admin/tenants", provKey, body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("provisioner create tenant: expected %d, got %d body=%s", http.StatusCreated, rr.Code, rr.Body.String())
	}
	var created createTenantResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return created
}

func TestProvisionerCreatesTenantWhoseKeyWorks(t *testing.T) {
	router, _ := newProvisionerGateway(t)

	created := provisionerCreateTenant(t, router, `{"name":"inst","external_ref":"inst-1"}`)
	if created.Tenant.ID == "" || created.Key == nil || created.Key.APIKey == "" {
		t.Fatalf("expected tenant + plaintext key, got %+v", created)
	}
	if created.Tenant.MaxSandboxes != provMaxDflt {
		t.Fatalf("omitted max_sandboxes: expected default %d, got %d", provMaxDflt, created.Tenant.MaxSandboxes)
	}

	rr := doJSON(t, router, http.MethodGet, "/sandboxes", created.Key.APIKey, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("tenant key list: expected %d, got %d body=%s", http.StatusOK, rr.Code, rr.Body.String())
	}
}

func TestProvisionerDeletesEmptyTenantOnly(t *testing.T) {
	router, sandboxStore := newProvisionerGateway(t)
	created := provisionerCreateTenant(t, router, `{"name":"del"}`)

	sandboxID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sandboxID, Status: "running", CreatedAt: 1, LastActiveAt: 1, TenantID: created.Tenant.ID,
		Kind: store.KindGeneral,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if rr := doJSON(t, router, http.MethodDelete, "/admin/tenants/"+created.Tenant.ID, provKey, ""); rr.Code != http.StatusConflict {
		t.Fatalf("delete with sandboxes: expected %d, got %d body=%s", http.StatusConflict, rr.Code, rr.Body.String())
	}

	if err := sandboxStore.Delete(sandboxID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	if rr := doJSON(t, router, http.MethodDelete, "/admin/tenants/"+created.Tenant.ID, provKey, ""); rr.Code != http.StatusNoContent {
		t.Fatalf("delete empty tenant: expected %d, got %d body=%s", http.StatusNoContent, rr.Code, rr.Body.String())
	}
	// Idempotent, like admin.
	if rr := doJSON(t, router, http.MethodDelete, "/admin/tenants/"+created.Tenant.ID, provKey, ""); rr.Code != http.StatusNoContent {
		t.Fatalf("delete gone tenant: expected %d, got %d", http.StatusNoContent, rr.Code)
	}
}

func TestProvisionerMaxSandboxesBounds(t *testing.T) {
	router, _ := newProvisionerGateway(t)

	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"max_sandboxes":0}`, http.StatusBadRequest},
		{`{"max_sandboxes":51}`, http.StatusBadRequest},
		{`{"max_sandboxes":-1}`, http.StatusBadRequest},
		{`{"max_sandboxes":1}`, http.StatusCreated},
		{`{"max_sandboxes":50}`, http.StatusCreated},
	} {
		rr := doJSON(t, router, http.MethodPost, "/admin/tenants", provKey, tc.body)
		if rr.Code != tc.want {
			t.Errorf("%s: expected %d, got %d body=%s", tc.body, tc.want, rr.Code, rr.Body.String())
		}
	}

	// Admin keeps unlimited and above-default.
	for _, body := range []string{`{"max_sandboxes":0}`, `{"max_sandboxes":51}`} {
		rr := doJSON(t, router, http.MethodPost, "/admin/tenants", provAdminKey, body)
		if rr.Code != http.StatusCreated {
			t.Errorf("admin %s: expected %d, got %d body=%s", body, http.StatusCreated, rr.Code, rr.Body.String())
		}
	}
}

func TestProvisionerUpdateMaxSandboxesBounds(t *testing.T) {
	router, sandboxStore := newProvisionerGateway(t)
	created := provisionerCreateTenant(t, router, `{"name":"bounds","max_sandboxes":5}`)
	path := "/admin/tenants/" + created.Tenant.ID

	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"max_sandboxes":0}`, http.StatusBadRequest},
		{`{"max_sandboxes":51}`, http.StatusBadRequest},
		{`{"max_sandboxes":-1}`, http.StatusBadRequest},
		{`{"max_sandboxes":1}`, http.StatusOK},
		{`{"max_sandboxes":50}`, http.StatusOK},
	} {
		rr := doJSON(t, router, http.MethodPatch, path, provKey, tc.body)
		if rr.Code != tc.want {
			t.Errorf("%s: expected %d, got %d body=%s", tc.body, tc.want, rr.Code, rr.Body.String())
		}
	}
	if stored, err := sandboxStore.GetTenant(created.Tenant.ID); err != nil || stored == nil || stored.MaxSandboxes != provMaxDflt {
		t.Fatalf("expected the last accepted value %d, got %+v err=%v", provMaxDflt, stored, err)
	}

	// Admin keeps unlimited and above-default.
	for _, body := range []string{`{"max_sandboxes":51}`, `{"max_sandboxes":0}`} {
		rr := doJSON(t, router, http.MethodPatch, path, provAdminKey, body)
		if rr.Code != http.StatusOK {
			t.Errorf("admin %s: expected %d, got %d body=%s", body, http.StatusOK, rr.Code, rr.Body.String())
		}
	}
}

// Only admin keys may set unlimited or above-default limits; every other role,
// including one a future change adds, gets the provisioner bounds.
func TestMaxSandboxesBoundsApplyToEveryNonAdminRole(t *testing.T) {
	cfg := &config.APIConfig{DefaultMaxSandboxes: provMaxDflt}
	for _, role := range []authRole{roleProvisioner, roleTenant, authRole("")} {
		for _, maxSandboxes := range []int{0, provMaxDflt + 1} {
			if maxSandboxesError(role, maxSandboxes, cfg) == "" {
				t.Errorf("role %q, max_sandboxes %d: expected a bounds error", role, maxSandboxes)
			}
		}
		if msg := maxSandboxesError(role, provMaxDflt, cfg); msg != "" {
			t.Errorf("role %q, max_sandboxes %d: unexpected error %q", role, provMaxDflt, msg)
		}
	}
	for _, maxSandboxes := range []int{0, provMaxDflt + 1, math.MaxInt32} {
		if msg := maxSandboxesError(roleAdmin, maxSandboxes, cfg); msg != "" {
			t.Errorf("admin, max_sandboxes %d: unexpected error %q", maxSandboxes, msg)
		}
	}
}

// Updating limits hands out no credentials: the response is the bare tenant and
// the tenant's keys are untouched.
func TestProvisionerUpdatesTenantLimitsWithoutTouchingKeys(t *testing.T) {
	router, sandboxStore := newProvisionerGateway(t)
	created := provisionerCreateTenant(t, router, `{"name":"inst","max_sandboxes":5}`)

	rr := doJSON(t, router, http.MethodPatch, "/admin/tenants/"+created.Tenant.ID, provKey, `{"max_sandboxes":20}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d body=%s", http.StatusOK, rr.Code, rr.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string]any{
		"id":            created.Tenant.ID,
		"name":          "inst",
		"external_ref":  "",
		"max_sandboxes": float64(20),
		"created_at":    float64(created.Tenant.CreatedAt),
	}
	if len(raw) != len(want) {
		t.Fatalf("response fields: got %v, want %v", raw, want)
	}
	for key, value := range want {
		if raw[key] != value {
			t.Fatalf("response %s: got %v, want %v (body=%s)", key, raw[key], value, rr.Body.String())
		}
	}

	keys, err := sandboxStore.ListAPIKeysByTenant(created.Tenant.ID)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != created.Key.ID || keys[0].RevokedAt != 0 {
		t.Fatalf("expected the single original active key, got %+v", keys)
	}
	if rr := doJSON(t, router, http.MethodGet, "/sandboxes", created.Key.APIKey, ""); rr.Code != http.StatusOK {
		t.Fatalf("tenant key after update: expected %d, got %d body=%s", http.StatusOK, rr.Code, rr.Body.String())
	}
}

func TestProvisionerDeniedRoutes(t *testing.T) {
	router, sandboxStore := newProvisionerGateway(t)
	created := provisionerCreateTenant(t, router, `{"name":"victim"}`)
	tenantID := created.Tenant.ID
	keyID := created.Key.ID

	sandboxID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sandboxID, Status: "running", CreatedAt: 1, LastActiveAt: 1,
		TenantID: tenantID, RunnerHTTPBase: "https://runner.invalid",
		Kind: store.KindGeneral,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/tenants", ""},
		{http.MethodGet, "/admin/tenants/" + tenantID, ""},
		{http.MethodGet, "/admin/tenants/" + tenantID + "/keys", ""},
		{http.MethodPost, "/admin/tenants/" + tenantID + "/keys", ""},
		{http.MethodDelete, "/admin/tenants/" + tenantID + "/keys/" + keyID, ""},
		{http.MethodGet, "/sandboxes", ""},
		{http.MethodPost, "/sandboxes", `{}`},
		{http.MethodGet, "/sandboxes/" + sandboxID, ""},
		{http.MethodDelete, "/sandboxes/" + sandboxID, ""},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/executions", `{"command":"id"}`},
		{http.MethodGet, "/sandboxes/" + sandboxID + "/executions/exec-1", ""},
		{http.MethodDelete, "/sandboxes/" + sandboxID + "/executions/exec-1", ""},
		{http.MethodGet, "/sandboxes/" + sandboxID + "/files?path=/tmp", ""},
		{http.MethodGet, "/sandboxes/" + sandboxID + "/files/content?path=/tmp/x", ""},
		{http.MethodPut, "/sandboxes/" + sandboxID + "/files?path=/tmp/x", "data"},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/files?path=/tmp/x", "data"},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/files/archive?path=/tmp/x", "data"},
		{http.MethodDelete, "/sandboxes/" + sandboxID + "/files?path=/tmp/x", ""},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/files/copy", `{"src":"/a","dest":"/b"}`},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/files/move", `{"src":"/a","dest":"/b"}`},
		{http.MethodPost, "/sandboxes/" + sandboxID + "/mkdir?path=/tmp/d", ""},
		{http.MethodGet, "/sandboxes/" + sandboxID + "/stat?path=/tmp/x", ""},
	}
	for _, rt := range routes {
		rr := doJSON(t, router, rt.method, rt.path, provKey, rt.body)
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s %s: expected %d, got %d body=%s", rt.method, rt.path, http.StatusForbidden, rr.Code, rr.Body.String())
		}
	}

	// The key list is untouched: no key was minted or revoked.
	keys, err := sandboxStore.ListAPIKeysByTenant(tenantID)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != keyID || keys[0].RevokedAt != 0 {
		t.Fatalf("expected the single original active key, got %+v", keys)
	}
}

// The create handler used to fall back to the admin pseudo-tenant for any role
// other than tenant. A provisioner must get 403 with no record written.
func TestProvisionerCannotCreateAdminOwnedSandbox(t *testing.T) {
	router, sandboxStore := newProvisionerGateway(t)

	rr := doJSON(t, router, http.MethodPost, "/sandboxes", provKey, `{}`)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected %d, got %d body=%s", http.StatusForbidden, rr.Code, rr.Body.String())
	}
	records, err := sandboxStore.List(store.KindFilter(store.AllKinds()...))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected no sandbox record, got %d", len(records))
	}
}

// The handler-level role checks hold on their own, without the middleware's
// path allowlist in front of them.
func TestSandboxHandlersRejectUnknownRoleWithoutMiddleware(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	cfg := withRunnerTLS(&config.APIConfig{DefaultMaxSandboxes: provMaxDflt})

	for name, handler := range map[string]http.Handler{
		"list":   handleListSandboxes(sqlite),
		"create": handleCreateSandbox(sqlite, sqlite, registry.New(45*time.Second), cfg, metrics.NewAPIRecorder(false), newTenantQuota(countTenantSandboxes(sqlite)), volumes.NewAttacher(nil, nil, volume.KindTar)),
	} {
		method := http.MethodGet
		if name == "create" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, "/sandboxes", strings.NewReader(`{}`))
		req = req.WithContext(withAuthIdentity(req.Context(), authIdentity{Role: roleProvisioner}))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s: expected %d, got %d body=%s", name, http.StatusForbidden, rr.Code, rr.Body.String())
		}
	}
	records, err := sqlite.List(store.KindFilter(store.AllKinds()...))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected no sandbox record, got %d", len(records))
	}
}

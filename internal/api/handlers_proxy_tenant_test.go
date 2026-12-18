package api

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// TestOwnerProxyReachesRunnerOnce checks that an owner request to a proxied
// route makes exactly one request to the runner. The route access matrix
// covers the denied callers.
func TestOwnerProxyReachesRunnerOnce(t *testing.T) {
	var upstreamHits atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	defer runner.Close()

	router, sandboxStore := newTestGateway(t, "admin-key")
	tenantA := mintTenantKey(t, router, `{"name":"a"}`)

	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sid, Status: "running", CreatedAt: 1, LastActiveAt: 1,
		TenantID: tenantA.Tenant.ID, RunnerHTTPBase: runner.URL,
		Kind: sandboxkind.General,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	owner := doJSON(t, router, http.MethodGet, "/sandboxes/"+sid+"/files", tenantA.Key.APIKey, "")
	if owner.Code != http.StatusOK {
		t.Fatalf("owner proxy: expected %d, got %d body=%s", http.StatusOK, owner.Code, owner.Body.String())
	}
	if hits := upstreamHits.Load(); hits != 1 {
		t.Fatalf("expected exactly one upstream request, got %d", hits)
	}
}

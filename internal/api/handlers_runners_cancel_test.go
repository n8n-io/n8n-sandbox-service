package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// cancelOnRelease cancels the request when the handler asks the registry to release
// the cordon, which it does right after the runner applied an uncordon: the client
// has given up by then.
type cancelOnRelease struct {
	*registry.MemoryRegistry
	cancel context.CancelFunc
}

func (reg cancelOnRelease) ReleaseCordon(id string, claimant registry.CordonClaimant) (bool, error) {
	released, err := reg.MemoryRegistry.ReleaseCordon(id, claimant)
	reg.cancel()
	return released, err
}

// A scaler key's DELETE that an admin takeover raced is undone by cordoning the runner
// again. That has to happen even when the client has given up on the DELETE.
func TestSetRunnerCordonScalerUncordonCanceledAfterAnAdminTakeover(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	reg := registry.New(45 * time.Second)
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	t.Cleanup(cancelRequest)
	router, err := NewGatewayRouter(sqlite, withRunnerTLS(&config.APIConfig{
		APIKeys:             map[string]struct{}{provAdminKey: {}},
		ProvisionerKeys:     map[string]struct{}{provKey: {}},
		ScalerKeys:          map[string]struct{}{scalerKey: {}},
		VolumePublisherKeys: map[string]struct{}{volumePublisherKey: {}},
		RunnerAPIKey:        "runner-key",
		MaxFileBytes:        1024,
		DefaultMaxSandboxes: provMaxDflt,
		HeartbeatGrace:      45 * time.Second,
	}), cancelOnRelease{reg, cancelRequest}, metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	fake := &fakeSandboxControl{}
	reg.Upsert("r-a", "https://127.0.0.1:9", startFakeRunnerControl(t, fake), true, false, 8, 2, 0)
	if rr := doJSON(t, router, http.MethodPut, "/admin/runners/r-a/cordon", scalerKey, ""); rr.Code != http.StatusOK {
		t.Fatalf("cordon: expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	fake.mu.Lock()
	fake.cordonHook = func(cordoned bool) {
		if !cordoned {
			if claimed, err := reg.ClaimCordon("r-a", registry.CordonClaimant{Name: "admin", MayTakeOver: true}); err != nil || !claimed {
				t.Errorf("admin takeover = %v, %v", claimed, err)
			}
		}
	}
	fake.mu.Unlock()

	req := httptest.NewRequest(http.MethodDelete, "/admin/runners/r-a/cordon", nil).WithContext(requestCtx)
	req.Header.Set("X-Api-Key", scalerKey)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if want := []bool{true, false, true}; !slices.Equal(fake.cordonCalls, want) {
		t.Fatalf("SetCordon calls = %v, want %v: the runner must end up cordoned although the client gave up", fake.cordonCalls, want)
	}
}

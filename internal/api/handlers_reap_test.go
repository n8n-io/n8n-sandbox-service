package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerhttp "github.com/n8n-io/sandbox-service/internal/runner"
	runnerconfig "github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

func TestSandboxProxyReapsStoreOnRunnerSandboxGone(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sandboxproxy.MarkSandboxGone(writer.Header())
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte(`{"error":"` + runnerruntime.ErrSandboxNotFound.Error() + `"}`))
	}))
	defer runner.Close()

	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	sandboxID := "11111111-1111-4111-8111-111111111111"
	if err := sqlite.Create(&store.SandboxRecord{
		ID:             sandboxID,
		Status:         "stopped",
		CreatedAt:      time.Now().Unix(),
		LastActiveAt:   time.Now().Unix(),
		RunnerHTTPBase: runner.URL,
		Kind:           sandboxkind.General,
	}); err != nil {
		t.Fatalf("Create() failed: %v", err)
	}

	router, err := NewGatewayRouter(sqlite, withRunnerTLS(&config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		RunnerAPIKey: "runner-key",
		MaxFileBytes: 1024,
	}), registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+sandboxID+"/executions", strings.NewReader(`{"command":"echo hi"}`))
	req.Header.Set("X-Api-Key", "public-key")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("exec status = %d, want 404", rr.Code)
	}

	rec, err := sqlite.GetAnyKind(sandboxID)
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if rec != nil {
		t.Fatal("expected sandbox record to be removed after runner sandbox gone")
	}

	getReq := httptest.NewRequest(http.MethodGet, "/sandboxes/"+sandboxID, nil)
	getReq.Header.Set("X-Api-Key", "public-key")
	getRR := httptest.NewRecorder()
	router.ServeHTTP(getRR, getReq)
	if getRR.Code != http.StatusNotFound {
		t.Fatalf("GET status = %d, want 404 after reap", getRR.Code)
	}
}

// deleteFailingStore makes reaping fail while leaving every other store
// operation intact.
type deleteFailingStore struct {
	store.SandboxStore
}

func (deleteFailingStore) Delete(string) error {
	return errors.New("delete unavailable")
}

func TestSandboxProxyDoesNotMarkActiveWhenReapDeleteFails(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sandboxproxy.MarkSandboxGone(writer.Header())
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte(`{"error":"` + runnerruntime.ErrSandboxNotFound.Error() + `"}`))
	}))
	defer runner.Close()

	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	sandboxID := "44444444-4444-4444-8444-444444444444"
	lastActive := time.Now().Unix() - 3600
	if err := sqlite.Create(&store.SandboxRecord{
		ID:             sandboxID,
		Status:         "stopped",
		CreatedAt:      lastActive,
		LastActiveAt:   lastActive,
		RunnerHTTPBase: runner.URL,
		Kind:           sandboxkind.General,
	}); err != nil {
		t.Fatalf("Create() failed: %v", err)
	}

	activity := NewActivityRecorder(sqlite, nil)
	router, err := NewGatewayRouter(deleteFailingStore{sqlite}, withRunnerTLS(&config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		RunnerAPIKey: "runner-key",
		MaxFileBytes: 1024,
	}), registry.New(45*time.Second), metrics.NewAPIRecorder(false), activity)
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+sandboxID+"/executions", strings.NewReader(`{"command":"echo hi"}`))
	req.Header.Set("X-Api-Key", "public-key")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("exec status = %d, want 404", rr.Code)
	}
	activity.write()

	rec, err := sqlite.GetAnyKind(sandboxID)
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if rec == nil {
		t.Fatal("expected sandbox record to survive the failed delete")
	}
	if rec.LastActiveAt != lastActive {
		t.Fatalf("LastActiveAt = %d, want %d unchanged: runner not-found must not count as activity", rec.LastActiveAt, lastActive)
	}
	if rec.Status != "stopped" {
		t.Fatalf("Status = %q, want %q: runner not-found must not revive the sandbox", rec.Status, "stopped")
	}
}

func TestSandboxProxyKeepsStoreOnRunnerExecutionNotFound(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte(`{"error":"execution not found"}`))
	}))
	defer runner.Close()

	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	sandboxID := "22222222-2222-4222-8222-222222222222"
	if err := sqlite.Create(&store.SandboxRecord{
		ID:             sandboxID,
		Status:         "running",
		CreatedAt:      time.Now().Unix(),
		LastActiveAt:   time.Now().Unix(),
		RunnerHTTPBase: runner.URL,
		Kind:           sandboxkind.General,
	}); err != nil {
		t.Fatalf("Create() failed: %v", err)
	}

	router, err := NewGatewayRouter(sqlite, withRunnerTLS(&config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		RunnerAPIKey: "runner-key",
		MaxFileBytes: 1024,
	}), registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	execID := "33333333-3333-4333-8333-333333333333"
	req := httptest.NewRequest(http.MethodGet, "/sandboxes/"+sandboxID+"/executions/"+execID, nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("exec status = %d, want 404", rr.Code)
	}

	rec, err := sqlite.GetAnyKind(sandboxID)
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	if rec == nil {
		t.Fatal("expected sandbox record to remain after execution not found")
	}
}

// daemonAt is a runtime whose sandbox is up at url. A proxied request to a running
// sandbox asks nothing else of it.
type daemonAt struct {
	runnerruntime.Runtime
	url string
}

func (d daemonAt) DaemonURL(context.Context, string) (string, error) {
	return d.url, nil
}

// The daemon is the guest's to control, so it can answer with the runner's
// sandbox-gone signal, as header and body. If the API took that for the runner's
// word, the guest could have its row deleted and keep running, untracked and
// outside its tenant's quota. The real runner handlers sit in between, since
// stripping the header is theirs to do and ignoring the body is the API's.
func TestSandboxProxyKeepsStoreOnDaemonForgedSandboxGone(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sandboxproxy.MarkSandboxGone(writer.Header())
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte(`{"error":"` + runnerruntime.ErrSandboxNotFound.Error() + `"}`))
	}))
	defer daemon.Close()

	rt := daemonAt{url: daemon.URL}
	runnerCfg := &runnerconfig.Config{MaxFileBytes: 1024}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandboxes/{id}/executions", runnerhttp.ExecProxyHandler(rt, runnerCfg, nil))
	mux.HandleFunc("GET /sandboxes/{id}/files", runnerhttp.ProxyHandler(rt, runnerCfg, nil))
	runner := newTestRunnerServer(t, mux)

	router, sandboxStore := newTestGateway(t, "admin-key")
	sandboxID := "55555555-5555-4555-8555-555555555555"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sandboxID, Status: "running", CreatedAt: 1, LastActiveAt: 1, RunnerHTTPBase: runner.URL,
		Kind: sandboxkind.General,
	}); err != nil {
		t.Fatalf("Create() failed: %v", err)
	}

	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/executions", `{"command":"echo hi"}`},
		{http.MethodGet, "/files?path=/tmp", ""},
	} {
		req := httptest.NewRequest(route.method, "/sandboxes/"+sandboxID+route.path, strings.NewReader(route.body))
		req.Header.Set("X-Api-Key", "admin-key")
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)

		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s: status = %d, want the daemon's 404: %s", route.method, route.path, rr.Code, rr.Body.String())
		}
		rec, err := sandboxStore.GetAnyKind(sandboxID)
		if err != nil {
			t.Fatalf("Get() failed: %v", err)
		}
		if rec == nil {
			t.Fatalf("%s %s: store row deleted on the daemon's word", route.method, route.path)
		}
	}
}

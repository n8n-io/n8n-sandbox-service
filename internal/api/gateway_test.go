package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func TestGatewayHandlesSandboxList(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		RunnerAPIKey: "runner-key",
		MaxFileBytes: 1024,
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d", http.StatusOK, rr.Code)
	}

	// Should return empty array for new database
	expected := `[]`
	if strings.TrimSpace(rr.Body.String()) != expected {
		t.Fatalf("expected %s, got %s", expected, rr.Body.String())
	}
}

// The archive route has no size limit of its own, only the body cap.
func TestGatewayCapsArchiveBody(t *testing.T) {
	var received atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		bodyBytes, _ := io.Copy(io.Discard, request.Body)
		received.Add(bodyBytes)
		writer.WriteHeader(http.StatusOK)
	}))

	router, sandboxStore := newTestGateway(t, "admin-key")
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sid, Status: "running", CreatedAt: 1, LastActiveAt: 1,
		TenantID: store.AdminTenantID, RunnerHTTPBase: runner.URL,
		Kind: store.KindGeneral,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+sid+"/files/archive?path=/tmp", strings.NewReader(strings.Repeat("x", 2048)))
	req.Header.Set("X-Api-Key", "admin-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d body=%s", http.StatusBadRequest, rr.Code, rr.Body.String())
	}
	if receivedCount := received.Load(); receivedCount > 1024 {
		t.Fatalf("runner received %d bytes, past the 1024-byte cap", receivedCount)
	}
}

// Only the runner may call the daemon's volume mount endpoint.
func TestGatewayDoesNotProxyVolumeMount(t *testing.T) {
	var received atomic.Int32
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		received.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))

	router, sandboxStore := newTestGateway(t, "admin-key")
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: sid, Status: "running", CreatedAt: 1, LastActiveAt: 1,
		TenantID: store.AdminTenantID, RunnerHTTPBase: runner.URL,
		Kind: store.KindGeneral,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	for _, path := range []string{"/volumes/mount", "/files/../volumes/mount"} {
		req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+sid+path, strings.NewReader(`{"volumes":[]}`))
		req.Header.Set("X-Api-Key", "admin-key")
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code < 300 {
			t.Errorf("POST %s: status %d, want it refused", path, rr.Code)
		}
	}
	if receivedCount := received.Load(); receivedCount != 0 {
		t.Fatalf("runner received %d requests, want none", receivedCount)
	}
}

func TestGatewayRejectsMissingPublicAPIKey(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		RunnerAPIKey: "runner-key",
		MaxFileBytes: 1024,
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected %d, got %d", http.StatusUnauthorized, rr.Code)
	}
}

func TestGatewayMetricsEndpointEnabledBypassesAuth(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(true), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	// Warm-up: an authenticated request so HTTPMiddleware records a series.
	// Scrapes only emit families that have at least one observed series.
	warm := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	warm.Header.Set("X-Api-Key", "public-key")
	router.ServeHTTP(httptest.NewRecorder(), warm)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d (body: %s)", http.StatusOK, rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"sandbox_http_requests_total",
		`role="api"`,
		`route="/sandboxes"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q", want)
		}
	}
}

// A public path with another method is refused before auth and metrics run, so
// the caller-chosen method is logged but never becomes a series.
func TestGatewayRejectsOtherMethodsOnPublicPaths(t *testing.T) {
	logs := captureLogs(t)
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(true), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/healthz", nil),
		httptest.NewRequest("FOO", "/metrics", nil),
	} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: status = %d, want %d", req.Method, req.URL.Path, rr.Code, http.StatusMethodNotAllowed)
		}
		if got := rr.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("%s %s: Allow = %q, want %q", req.Method, req.URL.Path, got, "GET, HEAD")
		}
	}

	head := httptest.NewRecorder()
	router.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	if head.Code != http.StatusOK {
		t.Errorf("HEAD /healthz: status = %d, want %d", head.Code, http.StatusOK)
	}

	var logged []string
	for _, logEntry := range logs() {
		logged = append(logged, fmt.Sprintf("%v %v %v", logEntry["method"], logEntry["path"], logEntry["status"]))
	}
	if want := []string{"POST /healthz 405", "FOO /metrics 405"}; !slices.Equal(logged, want) {
		t.Errorf("logged requests = %q, want %q", logged, want)
	}

	scrape := httptest.NewRecorder()
	router.ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := scrape.Body.String()
	if !strings.Contains(body, `route="/healthz",status="200"`) {
		t.Errorf("metrics body missing the HEAD /healthz series:\n%s", body)
	}
	for _, unwanted := range []string{`route="unmatched"`, `method="FOO"`, `method="other"`, `method="POST"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("metrics body contains %q", unwanted)
		}
	}
}

func TestGatewayMetricsEndpointDisabledReturns404(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:      map[string]struct{}{"public-key": {}},
		MaxFileBytes: 1024,
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected %d, got %d", http.StatusNotFound, rr.Code)
	}
}

var generalAndCodeKinds = runnerruntime.Kinds{runnerruntime.KindGeneral: {}, runnerruntime.KindCode: {}}

func TestGatewayServesOnlyTheConfiguredSandboxKinds(t *testing.T) {
	// An invalid body or id gets 400 from the handler, so 404 means no route.
	type route struct{ method, path string }
	codeRoutes := []route{
		{http.MethodPost, "/code/sandboxes"},
		{http.MethodPost, "/code/sandboxes/not-a-uuid/tasks"},
		{http.MethodDelete, "/code/sandboxes/not-a-uuid"},
		{http.MethodDelete, "/code/sandboxes/names/not*a*name"},
		{http.MethodDelete, "/code/sandboxes/not-a-uuid/tasks/t_1"},
		{http.MethodGet, "/code/sandboxes/not-a-uuid/tasks/t_1/outputs/result.json"},
	}
	generalRoutes := []route{
		{http.MethodPost, "/sandboxes"},
		{http.MethodGet, "/sandboxes/not-a-uuid"},
		{http.MethodDelete, "/sandboxes/not-a-uuid"},
		{http.MethodPost, "/sandboxes/not-a-uuid/executions"},
		{http.MethodGet, "/sandboxes/not-a-uuid/executions/e_1"},
		{http.MethodDelete, "/sandboxes/not-a-uuid/executions/e_1"},
		{http.MethodPost, "/sandboxes/not-a-uuid/files/copy"},
		{http.MethodPost, "/sandboxes/not-a-uuid/files/move"},
		{http.MethodGet, "/sandboxes/not-a-uuid/files"},
		{http.MethodGet, "/sandboxes/not-a-uuid/files/content"},
		{http.MethodPut, "/sandboxes/not-a-uuid/files"},
		{http.MethodPost, "/sandboxes/not-a-uuid/files"},
		{http.MethodPost, "/sandboxes/not-a-uuid/files/archive"},
		{http.MethodDelete, "/sandboxes/not-a-uuid/files"},
		{http.MethodPost, "/sandboxes/not-a-uuid/mkdir"},
		{http.MethodGet, "/sandboxes/not-a-uuid/stat"},
	}

	for _, tc := range []struct {
		name                  string
		kinds                 runnerruntime.Kinds
		wantGeneral, wantCode bool
	}{
		{name: "default", kinds: nil, wantGeneral: true},
		{name: "general", kinds: runnerruntime.Kinds{runnerruntime.KindGeneral: {}}, wantGeneral: true},
		{name: "code", kinds: runnerruntime.Kinds{runnerruntime.KindCode: {}}, wantCode: true},
		{name: "general,code", kinds: generalAndCodeKinds, wantGeneral: true, wantCode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlite, err := store.New(":memory:")
			if err != nil {
				t.Fatalf("create store: %v", err)
			}
			defer sqlite.Close()

			router, err := NewGatewayRouter(sqlite, &config.APIConfig{
				APIKeys:      map[string]struct{}{"public-key": {}},
				MaxFileBytes: 1024,
				SandboxKinds: tc.kinds,
			}, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sqlite, nil))
			if err != nil {
				t.Fatalf("create gateway router: %v", err)
			}

			check := func(routes []route, served bool) {
				t.Helper()
				for _, checkedRoute := range routes {
					req := httptest.NewRequest(checkedRoute.method, checkedRoute.path, strings.NewReader("{}"))
					req.Header.Set("X-Api-Key", "public-key")
					rr := httptest.NewRecorder()
					router.ServeHTTP(rr, req)

					if got := rr.Code != http.StatusNotFound; got != served {
						t.Fatalf("%s %s: served = %t (status %d), want %t: %s", checkedRoute.method, checkedRoute.path, got, rr.Code, served, rr.Body.String())
					}
				}
			}
			check(codeRoutes, tc.wantCode)
			check(generalRoutes, tc.wantGeneral)

			// GET /sandboxes has no invalid input, so check it on its own.
			req := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
			req.Header.Set("X-Api-Key", "public-key")
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if served := rr.Code == http.StatusOK; served != tc.wantGeneral {
				t.Fatalf("GET /sandboxes: status %d, want served = %t", rr.Code, tc.wantGeneral)
			}
		})
	}
}

func TestGatewayOmitsMetricsWhenOnDedicatedListener(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer sqlite.Close()

	router, err := NewGatewayRouter(sqlite, &config.APIConfig{
		APIKeys:           map[string]struct{}{"public-key": {}},
		MaxFileBytes:      1024,
		ListenAddr:        ":8080",
		MetricsListenAddr: ":9100",
	}, registry.New(45*time.Second), metrics.NewAPIRecorder(true), NewActivityRecorder(sqlite, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Api-Key", "public-key")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("/metrics: expected %d, got %d", http.StatusNotFound, rr.Code)
	}

	// The rest of the gateway is untouched.
	list := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	list.Header.Set("X-Api-Key", "public-key")
	listRR := httptest.NewRecorder()
	router.ServeHTTP(listRR, list)

	if listRR.Code != http.StatusOK {
		t.Fatalf("/sandboxes: expected %d, got %d", http.StatusOK, listRR.Code)
	}
}

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

func scrapeCodeMetrics(t *testing.T, recorder *metrics.APIRecorder, want ...string) string {
	t.Helper()
	response := httptest.NewRecorder()
	NewMetricsRouter(recorder).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()
	for _, sample := range want {
		if !strings.Contains(body, sample+"\n") {
			t.Errorf("missing sample %s", sample)
		}
	}
	return body
}

func TestCodeMetricsAggregateConcurrentCreatesAndTenants(t *testing.T) {
	sandboxStore := newSweepStore(t)
	recorder := metrics.NewAPIRecorder(true)
	RegisterCodeSandboxCounts(recorder, sandboxStore)
	cfg := codeGroupGatewayConfig()
	cfg.MaxFileBytes = 1024
	router, err := NewGatewayRouter(sandboxStore, cfg, newRegistryWithRunner(t, &fakeSandboxControl{}), recorder,
		NewActivityRecorder(sandboxStore, nil), WithSharedVolumes(newTestSharedVolumes(t, sandboxStore.(store.SharedVolumes))))
	if err != nil {
		t.Fatal(err)
	}
	publishCodeRuntimeVolume(t, router, "admin-key", codeTestRuntimeVolume)
	for _, name := range []string{"tenant-one", "tenant-two"} {
		tenant := mintTenantKey(t, router, `{"name":"`+name+`"}`)
		body := strings.Replace(codeCreateBody, `{`, `{"group":"w:private-`+name+`",`, 1)
		responses := make([]*httptest.ResponseRecorder, 3)
		var wait sync.WaitGroup
		for index := range responses {
			wait.Go(func() { responses[index] = postCreateCodeSandbox(t, router, tenant.Key.APIKey, body) })
		}
		wait.Wait()
		assertOneSandboxForName(t, responses)
		// An omitted group must not change the scope of an existing sandbox.
		postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	}
	body := scrapeCodeMetrics(t, recorder,
		`sandbox_code_requests_total{operation="create",outcome="created",role="api",scope_type="workflow"} 2`,
		`sandbox_code_requests_total{operation="create",outcome="reused",role="api",scope_type="workflow"} 6`,
		`sandbox_code_sandbox_create_duration_seconds_count{role="api",scope_type="workflow"} 2`,
		`sandbox_code_sandboxes{role="api",scope_type="workflow",state="ready"} 2`)
	if strings.Contains(body, "private-") || strings.Contains(body, "scope-1") {
		t.Fatal("scrape contains a group or sandbox name")
	}
}

func TestCodeMetricsCountRecoveredPanic(t *testing.T) {
	recorder := metrics.NewAPIRecorder(true)
	handler := codeRequests(recorder, "create", func(http.ResponseWriter, *http.Request) {
		panic("before headers")
	})
	response := httptest.NewRecorder()
	RecoveryMiddleware(handler).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500", response.Code)
	}
	scrapeCodeMetrics(t, recorder, `sandbox_code_requests_total{operation="create",outcome="5xx",role="api",scope_type="unknown"} 1`)
}

func TestCodeMetricsCountAbortedStreams(t *testing.T) {
	recorder := metrics.NewAPIRecorder(true)
	handler := codeRequests(recorder, "output", func(writer http.ResponseWriter, _ *http.Request) {
		setCodeScope(writer, "e:private")
		writer.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	})
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value by identity.
			t.Fatalf("expected stream abort, got %v", recovered)
		}
		scrapeCodeMetrics(t, recorder, `sandbox_code_requests_total{operation="output",outcome="aborted",role="api",scope_type="execution"} 1`)
	}()
	handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

func TestCodeMetricsRejections(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusTooManyRequests)
	}))
	router, sandboxStore, recorder := newMeteredCodeGroupGateway(t, nil)
	RegisterCodeSandboxCounts(recorder, sandboxStore)
	record := seedCodeSandboxRecord(t, sandboxStore, store.SandboxRecord{Group: "p:private", RunnerHTTPBase: runner.URL})
	if response := postTask(router, record.ID, "admin-key", "parts"); response.Code != http.StatusTooManyRequests {
		t.Fatalf("upstream refusal: %d %s", response.Code, response.Body.String())
	}
	limiter := limits.NewKeyedLimiter(1)
	limiter.TryAcquire("tenant")
	limited := tenantLimit(limiter, recorder)(func(http.ResponseWriter, *http.Request) { t.Fatal("limit bypassed") })
	request := httptest.NewRequest(http.MethodPost, "/code/sandboxes", nil)
	request = request.WithContext(withAuthIdentity(request.Context(), authIdentity{Role: roleTenant, TenantID: "tenant"}))
	codeRequests(recorder, "create", limited)(httptest.NewRecorder(), request)
	scrapeCodeMetrics(t, recorder,
		`sandbox_code_requests_total{operation="submit",outcome="upstream_429",role="api",scope_type="project"} 1`,
		`sandbox_code_requests_total{operation="create",outcome="tenant_429",role="api",scope_type="unknown"} 1`,
		`sandbox_code_sandboxes{role="api",scope_type="project",state="ready"} 1`)
	if err := sandboxStore.Delete(record.ID); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scrapeCodeMetrics(t, recorder), "sandbox_code_sandboxes{") {
		t.Fatal("deleted sandbox still counted")
	}
}

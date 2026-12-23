package api

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

const (
	codeProxySandboxID    = "cccccccc-1111-4111-8111-cccccccccccc"
	taskTestContentType   = "multipart/form-data; boundary=b"
	codeProxyMaxTaskInput = 1024
)

func newCodeProxyTestGateway(t *testing.T) (http.Handler, store.SandboxStore, *ActivityRecorder) {
	t.Helper()
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })

	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	cfg.MaxFileBytes = 1 << 20 // 1 MiB
	cfg.MaxTaskInputBytes = codeProxyMaxTaskInput
	cfg.DefaultMaxSandboxes = 50
	cfg.SandboxKinds = generalAndCodeKinds
	cfg.ActivityWriteInterval = time.Hour
	activity := NewActivityRecorder(sqlite, cfg)
	router, err := NewGatewayRouter(sqlite, cfg, registry.New(45*time.Second), metrics.NewAPIRecorder(false), activity)
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, sqlite, activity
}

func createCodeProxySandbox(t *testing.T, sandboxStore store.SandboxStore, id, tenantID, runnerURL string, kind sandboxkind.Kind, lastActiveAt int64) {
	t.Helper()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: id, Status: "running", CreatedAt: lastActiveAt, LastActiveAt: lastActiveAt,
		TenantID: tenantID, RunnerHTTPBase: runnerURL, Ephemeral: true,
		Kind: kind, Name: "scope-" + id,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
}

func postTask(router http.Handler, id, apiKey, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/code/sandboxes/"+id+"/tasks", strings.NewReader(body))
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Content-Type", taskTestContentType)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func TestCodeTaskIsProxiedToRunner(t *testing.T) {
	var gotPath, gotKey, gotContentType, gotBody string
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotPath, gotKey, gotContentType = request.URL.Path, request.Header.Get("X-Api-Key"), request.Header.Get("Content-Type")
		body, _ := io.ReadAll(request.Body)
		gotBody = string(body)
		writer.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = writer.Write([]byte(`{"type":"done"}` + "\n"))
	}))

	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	stale := time.Now().Unix() - 60
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, tenant.Tenant.ID, runner.URL, sandboxkind.Code, stale)

	rr := postTask(router, codeProxySandboxID, tenant.Key.APIKey, "parts")
	if rr.Code != http.StatusOK || rr.Body.String() != `{"type":"done"}`+"\n" {
		t.Fatalf("got %d %q, want the runner's events", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
	}
	if want := "/sandboxes/" + codeProxySandboxID + "/tasks"; gotPath != want {
		t.Errorf("runner path = %q, want %q", gotPath, want)
	}
	if gotKey != "runner-key" {
		t.Errorf("runner X-Api-Key = %q, want the runner key, not the tenant's", gotKey)
	}
	if gotContentType != taskTestContentType || gotBody != "parts" {
		t.Errorf("runner got Content-Type %q body %q", gotContentType, gotBody)
	}

	activity.write()
	if rec := mustGet(t, sandboxStore, codeProxySandboxID); rec.LastActiveAt <= stale {
		t.Errorf("last_active_at = %d, want a fresh timestamp", rec.LastActiveAt)
	}
}

func TestCodeTaskDeleteIsProxiedToRunner(t *testing.T) {
	var runnerHits atomic.Int32
	var gotMethod, gotPath string
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		runnerHits.Add(1)
		gotMethod, gotPath = request.Method, request.URL.Path
		writer.WriteHeader(http.StatusAccepted)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, tenant.Tenant.ID, runner.URL, sandboxkind.Code, time.Now().Unix())

	for taskID, want := range map[string]int{"t_1": http.StatusAccepted, "bad.id": http.StatusBadRequest} {
		req := httptest.NewRequest(http.MethodDelete, "/code/sandboxes/"+codeProxySandboxID+"/tasks/"+taskID, nil)
		req.Header.Set("X-Api-Key", tenant.Key.APIKey)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Errorf("task %q: status = %d, want %d: %s", taskID, rr.Code, want, rr.Body.String())
		}
	}
	if got := runnerHits.Load(); got != 1 {
		t.Fatalf("runner hits = %d, want 1: an invalid task id must not reach the runner", got)
	}
	if want := "/sandboxes/" + codeProxySandboxID + "/tasks/t_1"; gotMethod != http.MethodDelete || gotPath != want {
		t.Errorf("runner got %s %s, want DELETE %s", gotMethod, gotPath, want)
	}
}

// The daemon answers 202 for a cancel, 204 for an output deletion, and 404
// for an unknown task. The API relays each one as it is.
func TestCodeTaskDeleteRelaysDaemonStatus(t *testing.T) {
	const notFoundBody = `{"error":"task not running","code":404,"reason":"not_found"}`
	statusByTaskID := map[string]int{"running": http.StatusAccepted, "finished": http.StatusNoContent, "unknown": http.StatusNotFound}
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		status := statusByTaskID[path.Base(request.URL.Path)]
		if status == http.StatusNotFound {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(status)
			_, _ = writer.Write([]byte(notFoundBody))
			return
		}
		writer.WriteHeader(status)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, tenant.Tenant.ID, runner.URL, sandboxkind.Code, time.Now().Unix())

	for taskID, want := range statusByTaskID {
		req := httptest.NewRequest(http.MethodDelete, "/code/sandboxes/"+codeProxySandboxID+"/tasks/"+taskID, nil)
		req.Header.Set("X-Api-Key", tenant.Key.APIKey)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Errorf("task %q: status = %d, want %d: %s", taskID, rr.Code, want, rr.Body.String())
		}
		if want == http.StatusNotFound && rr.Body.String() != notFoundBody {
			t.Errorf("task %q: body = %q, want the daemon's body", taskID, rr.Body.String())
		}
	}
}

func getTaskOutput(router http.Handler, id, apiKey, taskAndFile string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/code/sandboxes/"+id+"/tasks/"+taskAndFile, nil)
	req.Header.Set("X-Api-Key", apiKey)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func TestCodeTaskOutputIsProxiedToRunner(t *testing.T) {
	var gotMethod, gotPath, gotKey string
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotMethod, gotPath, gotKey = request.Method, request.URL.Path, request.Header.Get("X-Api-Key")
		writer.Header().Set("Content-Type", "application/octet-stream")
		_, _ = writer.Write([]byte("file"))
	}))

	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	stale := time.Now().Unix() - 60
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, tenant.Tenant.ID, runner.URL, sandboxkind.Code, stale)

	rr := getTaskOutput(router, codeProxySandboxID, tenant.Key.APIKey, "t_1/outputs/bin/a%20b.txt")
	if rr.Code != http.StatusOK || rr.Body.String() != "file" {
		t.Fatalf("got %d %q, want the runner's file", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want application/octet-stream", ct)
	}
	if want := "/sandboxes/" + codeProxySandboxID + "/tasks/t_1/outputs/bin/a b.txt"; gotMethod != http.MethodGet || gotPath != want {
		t.Errorf("runner got %s %q, want GET %q", gotMethod, gotPath, want)
	}
	if gotKey != "runner-key" {
		t.Errorf("runner X-Api-Key = %q, want the runner key, not the tenant's", gotKey)
	}

	activity.write()
	if rec := mustGet(t, sandboxStore, codeProxySandboxID); rec.LastActiveAt <= stale {
		t.Errorf("last_active_at = %d, want a fresh timestamp", rec.LastActiveAt)
	}
}

// The upstream counter proves each refusal happens before anything leaves the
// API.
func TestCodeTaskOutputRefusesInvalidRequests(t *testing.T) {
	var upstreamHits atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	tenantA := mintTenantKey(t, router, `{"name":"a"}`)
	tenantB := mintTenantKey(t, router, `{"name":"b"}`)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, tenantA.Tenant.ID, runner.URL, sandboxkind.Code, time.Now().Unix())

	for _, tc := range []struct {
		name, taskAndFile, key string
		want                   int
	}{
		{"other tenant's sandbox", "t_1/outputs/result.json", tenantB.Key.APIKey, http.StatusNotFound},
		{"invalid task id", "bad.id/outputs/result.json", tenantA.Key.APIKey, http.StatusBadRequest},
		{"no file path", "t_1/outputs/", tenantA.Key.APIKey, http.StatusBadRequest},
		{"encoded parent directory", "t_1/outputs/%2e%2e%2fsecret", tenantA.Key.APIKey, http.StatusBadRequest},
		{"encoded backslash", "t_1/outputs/a%5Cb", tenantA.Key.APIKey, http.StatusBadRequest},
		{"path too long", "t_1/outputs/" + strings.Repeat("a", 1025), tenantA.Key.APIKey, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := getTaskOutput(router, codeProxySandboxID, tc.key, tc.taskAndFile); rr.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
	if hitCount := upstreamHits.Load(); hitCount != 0 {
		t.Fatalf("runner hits = %d, want 0", hitCount)
	}
}

// Neither direction is buffered: the runner reads the first part of the upload
// while the client still holds the rest, and the client reads the first event
// while the runner still holds the last.
func TestCodeTaskStreamsBothWays(t *testing.T) {
	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	firstPartRead := make(chan struct{})
	firstEventRead := make(chan struct{})
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		buf := make([]byte, len("first"))
		if _, err := io.ReadFull(request.Body, buf); err != nil || string(buf) != "first" {
			t.Errorf("first part = %q, %v", buf, err)
			return
		}
		if got := activity.takeUnwritten()[codeProxySandboxID]; got == 0 {
			t.Error("no activity during task upload")
		}
		close(firstPartRead)
		if rest, _ := io.ReadAll(request.Body); string(rest) != "rest" {
			t.Errorf("rest = %q, want rest", rest)
		}
		writer.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = writer.Write([]byte(`{"type":"accepted"}` + "\n"))
		writer.(http.Flusher).Flush()
		select {
		case <-firstEventRead:
		case <-time.After(5 * time.Second):
			t.Error("the first event did not reach the client before the stream ended")
		}
		_, _ = writer.Write([]byte(`{"type":"done"}` + "\n"))
	}))

	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())
	api := httptest.NewServer(router)
	defer api.Close()

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("first"))
		select {
		case <-firstPartRead:
		case <-time.After(5 * time.Second):
			t.Error("the first part did not reach the runner before the upload ended")
		}
		_, _ = pw.Write([]byte("rest"))
		_ = pw.Close()
	}()

	req, err := http.NewRequest(http.MethodPost, api.URL+"/code/sandboxes/"+codeProxySandboxID+"/tasks", pr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Api-Key", "admin-key")
	req.Header.Set("Content-Type", taskTestContentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	lines := bufio.NewReader(resp.Body)
	first, err := lines.ReadString('\n')
	if err != nil || first != `{"type":"accepted"}`+"\n" {
		t.Fatalf("first event = %q, %v", first, err)
	}
	if got := activity.numActiveRequests(codeProxySandboxID); got != 1 {
		t.Errorf("active requests during stream = %d, want 1", got)
	}
	close(firstEventRead)
	last, err := lines.ReadString('\n')
	if err != nil || last != `{"type":"done"}`+"\n" {
		t.Fatalf("last event = %q, %v", last, err)
	}
}

func TestCodeTaskOutputActivityBeforeHeadersAndAtCompletion(t *testing.T) {
	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	var clock atomic.Int64
	clock.Store(t0)
	activity.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		for _, at := range []int64{t0, t0 + 5} {
			clock.Store(at)
			if got := activity.takeUnwritten()[codeProxySandboxID]; got != at {
				t.Errorf("activity before output headers = %d, want %d", got, at)
			}
		}
		clock.Store(t0 + 7)
		writer.WriteHeader(http.StatusOK)
	}))
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())
	if response := getTaskOutput(router, codeProxySandboxID, "admin-key", "task/outputs/file"); response.Code != http.StatusOK {
		t.Fatalf("output status = %d", response.Code)
	}
	clock.Store(t0 + 10)
	if got := activity.takeUnwritten()[codeProxySandboxID]; got != t0+7 {
		t.Errorf("activity after output = %d, want %d", got, t0+7)
	}
}

func TestCodeTaskQuickServerErrorDoesNotRefreshActivity(t *testing.T) {
	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())
	if response := postTask(router, codeProxySandboxID, "admin-key", "parts"); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("task status = %d", response.Code)
	}
	if batch := activity.takeUnwritten(); len(batch) != 0 {
		t.Errorf("server error counted as activity: %v", batch)
	}
}

// A runner that refuses a task before the upload ends gets its answer to the
// client while the client still holds the upload open.
func TestCodeTaskRelaysEarlyRejection(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = http.NewResponseController(writer).EnableFullDuplex()
		buf := make([]byte, len("spec"))
		if _, err := io.ReadFull(request.Body, buf); err != nil {
			t.Errorf("read spec: %v", err)
		}
		writer.Header().Set("Connection", "close")
		_ = http.NewResponseController(writer).SetReadDeadline(time.Now())
		http.Error(writer, "no free lane", http.StatusTooManyRequests)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())
	handlerDone := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer close(handlerDone)
		router.ServeHTTP(writer, request)
	}))
	defer api.Close()

	conn, err := net.DialTimeout("tcp", api.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Leave the chunked upload open after the spec.
	if _, err := fmt.Fprintf(conn, "POST /code/sandboxes/%s/tasks HTTP/1.1\r\nHost: localhost\r\nX-Api-Key: admin-key\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nspec\r\n", codeProxySandboxID, taskTestContentType); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusTooManyRequests || !resp.Close {
		t.Fatalf("status = %d, close = %v; want 429 and close", resp.StatusCode, resp.Close)
	}
	// The handler holds the tenant's request slot until it returns.
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return while the upload stayed open")
	}
}

// The upstream counter proves each refusal happens before anything leaves the
// API.
func TestCodeTaskRefusesSandboxesTheCallerCannotUse(t *testing.T) {
	var upstreamHits atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	tenantA := mintTenantKey(t, router, `{"name":"a"}`)
	tenantB := mintTenantKey(t, router, `{"name":"b"}`)
	now := time.Now().Unix()

	const (
		ownCode   = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
		ownIdle   = "aaaaaaaa-2222-4222-8222-aaaaaaaaaaaa"
		ownOther  = "aaaaaaaa-3333-4333-8333-aaaaaaaaaaaa"
		adminCode = "aaaaaaaa-4444-4444-8444-aaaaaaaaaaaa"
		missing   = "aaaaaaaa-5555-4555-8555-aaaaaaaaaaaa"
	)
	createCodeProxySandbox(t, sandboxStore, ownCode, tenantA.Tenant.ID, runner.URL, sandboxkind.Code, now)
	createCodeProxySandbox(t, sandboxStore, ownIdle, tenantA.Tenant.ID, runner.URL, sandboxkind.Code, 1)
	createCodeProxySandbox(t, sandboxStore, ownOther, tenantA.Tenant.ID, runner.URL, sandboxkind.General, now)
	createCodeProxySandbox(t, sandboxStore, adminCode, store.AdminTenantID, runner.URL, sandboxkind.Code, now)

	for _, tc := range []struct {
		name, id, key string
		want          int
	}{
		{"other tenant's sandbox", ownCode, tenantB.Key.APIKey, http.StatusNotFound},
		{"admin sandbox with a tenant key", adminCode, tenantA.Key.APIKey, http.StatusNotFound},
		{"past its idle window", ownIdle, tenantA.Key.APIKey, http.StatusNotFound},
		{"general sandbox", ownOther, tenantA.Key.APIKey, http.StatusNotFound},
		{"missing", missing, tenantA.Key.APIKey, http.StatusNotFound},
		{"invalid id", "not-a-uuid", tenantA.Key.APIKey, http.StatusBadRequest},
		{"unknown key", ownCode, "nope", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rr := postTask(router, tc.id, tc.key, "parts"); rr.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
	if hitCount := upstreamHits.Load(); hitCount != 0 {
		t.Fatalf("runner hits = %d, want 0", hitCount)
	}

	if rr := postTask(router, ownCode, tenantA.Key.APIKey, "parts"); rr.Code != http.StatusOK {
		t.Fatalf("owner: status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}

// The API refuses the new task itself. The outputs and the delete of an
// earlier task still reach the runner.
func TestDrainingCodeSandboxRefusesOnlyNewTasks(t *testing.T) {
	var taskPosts, otherRequests atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			taskPosts.Add(1)
		} else {
			otherRequests.Add(1)
		}
		writer.WriteHeader(http.StatusNoContent)
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	now := time.Now().Unix()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: codeProxySandboxID, Status: "running", CreatedAt: now, LastActiveAt: now,
		TenantID: tenant.Tenant.ID, RunnerHTTPBase: runner.URL, Ephemeral: true,
		Kind: sandboxkind.Code, Name: "scope", DrainingSince: now,
	}); err != nil {
		t.Fatalf("create draining sandbox: %v", err)
	}

	logs := captureLogs(t)
	rr := postTask(router, codeProxySandboxID, tenant.Key.APIKey, "parts")
	if want := `{"error":"sandbox is draining","code":410,"reason":"draining"}` + "\n"; rr.Code != http.StatusGone || rr.Body.String() != want {
		t.Fatalf("new task: got %d %q, want 410 %q", rr.Code, rr.Body.String(), want)
	}
	if events := logs(); len(events) != 1 || events[0]["sandbox_id"] != codeProxySandboxID {
		t.Errorf("log events of the refused task = %v, want one with the sandbox id", events)
	}
	// Another tenant must not learn that the sandbox exists or drains.
	other := mintTenantKey(t, router, `{"name":"other"}`)
	if rr := postTask(router, codeProxySandboxID, other.Key.APIKey, "parts"); rr.Code != http.StatusNotFound {
		t.Fatalf("new task of another tenant: status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	if got := taskPosts.Load(); got != 0 {
		t.Fatalf("task posts on the runner = %d, want 0", got)
	}

	if rr := getTaskOutput(router, codeProxySandboxID, tenant.Key.APIKey, "t_1/outputs/result.json"); rr.Code != http.StatusNoContent {
		t.Errorf("task output: status = %d, want the runner's 204: %s", rr.Code, rr.Body.String())
	}
	req := httptest.NewRequest(http.MethodDelete, "/code/sandboxes/"+codeProxySandboxID+"/tasks/t_1", nil)
	req.Header.Set("X-Api-Key", tenant.Key.APIKey)
	deleted := httptest.NewRecorder()
	router.ServeHTTP(deleted, req)
	if deleted.Code != http.StatusNoContent {
		t.Errorf("task delete: status = %d, want the runner's 204: %s", deleted.Code, deleted.Body.String())
	}
	if got := otherRequests.Load(); got != 2 {
		t.Errorf("other requests on the runner = %d, want 2", got)
	}
}

// The 410 of a draining sandbox reaches the client while the client still
// holds the upload open.
func TestDrainingCodeSandboxRefusesANewTaskBeforeItsUpload(t *testing.T) {
	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	now := time.Now().Unix()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: codeProxySandboxID, Status: "running", CreatedAt: now, LastActiveAt: now,
		TenantID: store.AdminTenantID, RunnerHTTPBase: "https://127.0.0.1:9", Ephemeral: true,
		Kind: sandboxkind.Code, Name: "scope", DrainingSince: now,
	}); err != nil {
		t.Fatalf("create draining sandbox: %v", err)
	}
	handlerDone := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer close(handlerDone)
		router.ServeHTTP(writer, request)
	}))
	defer api.Close()

	conn, err := net.DialTimeout("tcp", api.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Send no part of the chunked upload.
	if _, err := fmt.Fprintf(conn, "POST /code/sandboxes/%s/tasks HTTP/1.1\r\nHost: localhost\r\nX-Api-Key: admin-key\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n", codeProxySandboxID, taskTestContentType); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusGone || !resp.Close {
		t.Fatalf("status = %d, close = %v; want 410 and close", resp.StatusCode, resp.Close)
	}
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return while the upload stayed open")
	}
}

// The body may exceed the input limit by the room for the spec and the
// multipart headers, and no more.
func TestCodeTaskCapsBody(t *testing.T) {
	maxBody := codetask.MaxBodyBytes(codeProxyMaxTaskInput)
	for _, tc := range []struct {
		size int64
		want int
	}{
		{maxBody, http.StatusOK},
		{maxBody + 1, http.StatusBadRequest},
	} {
		var received atomic.Int64
		runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			bodyBytes, _ := io.Copy(io.Discard, request.Body)
			received.Add(bodyBytes)
			writer.WriteHeader(http.StatusOK)
		}))

		router, sandboxStore, _ := newCodeProxyTestGateway(t)
		createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())

		rr := postTask(router, codeProxySandboxID, "admin-key", strings.Repeat("x", int(tc.size)))
		if rr.Code != tc.want {
			t.Fatalf("%d-byte body: status = %d, want %d: %s", tc.size, rr.Code, tc.want, rr.Body.String())
		}
		if receivedBytes := received.Load(); receivedBytes > maxBody {
			t.Fatalf("%d-byte body: runner received %d bytes, past the %d-byte cap", tc.size, receivedBytes, maxBody)
		}
	}
}

// A full sandbox's 429 is the client's signal to try the next shard, so it
// reaches the client as the runner sent it.
func TestCodeTaskRelaysRunnerRejection(t *testing.T) {
	const body = `{"error":"no free lane","code":429,"reason":"sandbox_full"}`
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Retry-After", "1")
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = writer.Write([]byte(body))
	}))

	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())

	rr := postTask(router, codeProxySandboxID, "admin-key", "parts")
	if rr.Code != http.StatusTooManyRequests || rr.Body.String() != body || rr.Header().Get("Retry-After") != "1" {
		t.Fatalf("got %d %q Retry-After %q, want the runner's 429", rr.Code, rr.Body.String(), rr.Header().Get("Retry-After"))
	}
}

func TestCodeTaskDropsSandboxTheRunnerNoLongerKnows(t *testing.T) {
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sandboxproxy.MarkSandboxGone(writer.Header())
		writer.WriteHeader(http.StatusNotFound)
	}))

	router, sandboxStore, activity := newCodeProxyTestGateway(t)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, runner.URL, sandboxkind.Code, time.Now().Unix())

	if rr := postTask(router, codeProxySandboxID, "admin-key", "parts"); rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	rec, err := sandboxStore.GetCodeSandbox(codeProxySandboxID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if rec != nil {
		t.Fatal("record kept after the runner reported the sandbox gone")
	}
	if batch := activity.takeUnwritten(); len(batch) != 0 {
		t.Errorf("gone response counted as activity: %v", batch)
	}
}

// Over plain http the runner API key would travel in the clear.
func TestCodeTaskRefusesNonHTTPSRunner(t *testing.T) {
	router, sandboxStore, _ := newCodeProxyTestGateway(t)
	createCodeProxySandbox(t, sandboxStore, codeProxySandboxID, store.AdminTenantID, "http://127.0.0.1:9", sandboxkind.Code, time.Now().Unix())

	if rr := postTask(router, codeProxySandboxID, "admin-key", "parts"); rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rr.Code, rr.Body.String())
	}
}

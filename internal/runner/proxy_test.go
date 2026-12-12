package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

const proxyTestSandboxID = "550e8400-e29b-41d4-a716-446655440000"

// Every handler that can wake a sandbox goes through resolveDaemonURL, so they all
// have to refuse a recovery rather than only the plain proxy.
var wakingHandlers = map[string]func(runnerruntime.Runtime, *config.Config, *metrics.RunnerRecorder) http.HandlerFunc{
	"proxy":        ProxyHandler,
	"upload proxy": UploadProxyHandler,
	"exec proxy":   ExecProxyHandler,
	"task proxy":   TaskProxyHandler,
}

// MaxFileBytes and MaxTaskInputBytes have to be set for the upload and task
// proxies, which enforce them on every body they forward and would otherwise
// reject this one as too large before proxying.
func proxyTestConfig() *config.Config {
	return &config.Config{MaxFileBytes: 1 << 20, MaxTaskInputBytes: 1 << 20}
}

func proxyTestRequest() *http.Request {
	body := `{"command":"echo hello","exec_id":"exec-after-recovery"}`
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+proxyTestSandboxID+"/executions", strings.NewReader(body))
	req.SetPathValue("id", proxyTestSandboxID)
	return req
}

// The request that drove a recovery is refused, not proxied. The sandbox is up by
// then, so a 200 here would look entirely healthy while the processes an earlier
// request started, and the daemon's execution history, are gone — a loss the client
// would otherwise meet as a bug in its own code.
//
// The retry is the other half, and the reason refusing is safe at all: the recovery
// runs before the refusal, so the sandbox is reachable by the time the client comes
// back and the retry the 409 asks for is not a gamble. Both are asserted here
// because either alone passes for a broken handler — one that refuses without ever
// recovering leaves the client retrying into a sandbox that is still down, and one
// that recovers without refusing hands back the silent 200 the status exists to
// prevent.
func TestProxyHandlersRefuseARecoveryThenServeTheRetry(t *testing.T) {
	for name, newHandler := range wakingHandlers {
		t.Run(name, func(t *testing.T) {
			var daemonHits atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				daemonHits.Add(1)
				writer.Header().Set("Content-Type", "application/x-ndjson")
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			rt := &fakeRuntime{
				daemonURL: daemon.URL,
				daemonErr: runnerruntime.ErrSandboxNotRunning,
				recovered: true,
			}
			handler := newHandler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, proxyTestRequest())

			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
			}
			if got := daemonHits.Load(); got != 0 {
				t.Errorf("daemon hits = %d, want 0: a request whose sandbox was recovered under it must not be proxied", got)
			}
			if got := rec.Header().Get(sandboxproxy.SandboxRestartedHeader); got != "1" {
				t.Errorf("%s = %q, want 1; it is the channel that survives both proxy hops", sandboxproxy.SandboxRestartedHeader, got)
			}
			var payload struct {
				Error  string `json:"error"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode body %q: %v", rec.Body.String(), err)
			}
			if payload.Reason != "sandbox_restarted" {
				t.Errorf("reason = %q, want sandbox_restarted", payload.Reason)
			}
			if payload.Error == "" {
				t.Error("body has no error message to show a client")
			}

			// The retry the 409 asked for, on the same runtime the refusal left behind.
			// It reaches the daemon without driving a second wake, which is what makes it
			// deterministic rather than a client guessing when to come back.
			retry := httptest.NewRecorder()
			handler.ServeHTTP(retry, proxyTestRequest())

			if retry.Code != http.StatusOK {
				t.Fatalf("retry status = %d, want 200: %s", retry.Code, retry.Body.String())
			}
			if got := retry.Header().Get(sandboxproxy.SandboxRestartedHeader); got != "" {
				t.Errorf("retry %s = %q, want it unset: one crash is reported once", sandboxproxy.SandboxRestartedHeader, got)
			}
			if got := daemonHits.Load(); got != 1 {
				t.Errorf("daemon hits = %d, want 1: the retry has to land on the recovered sandbox", got)
			}
		})
	}
}

// The guard against the crash contract leaking into ordinary wakes, which are
// transparent by design: nothing was lost, so there is nothing to report.
func TestProxyHandlersDoNotRefuseAnOrdinaryWake(t *testing.T) {
	for name, newHandler := range wakingHandlers {
		t.Run(name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/x-ndjson")
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			rt := &fakeRuntime{
				daemonURL: daemon.URL,
				daemonErr: runnerruntime.ErrSandboxNotRunning,
			}
			rec := httptest.NewRecorder()
			newHandler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, proxyTestRequest())

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get(sandboxproxy.SandboxRestartedHeader); got != "" {
				t.Errorf("%s = %q on an ordinary wake, want it unset", sandboxproxy.SandboxRestartedHeader, got)
			}
		})
	}
}

func deleteTaskRequest() *http.Request {
	req := httptest.NewRequest(http.MethodDelete, "/sandboxes/"+proxyTestSandboxID+"/tasks/t_1", nil)
	req.SetPathValue("id", proxyTestSandboxID)
	req.SetPathValue("task_id", "t_1")
	return req
}

// proxyCase is a proxy handler with a request that its route serves.
type proxyCase struct {
	handler func(runnerruntime.Runtime, *config.Config, *metrics.RunnerRecorder) http.HandlerFunc
	request func() *http.Request
}

// proxyCases returns every handler that proxies to the daemon: the waking
// handlers, the delete handlers and the drain handler.
func proxyCases() map[string]proxyCase {
	cases := map[string]proxyCase{
		"delete execution": {DeleteExecutionHandler, deleteExecutionRequest},
		"delete task":      {DeleteTaskHandler, deleteTaskRequest},
		"drain":            {DrainHandler, drainRequest},
	}
	for name, newHandler := range wakingHandlers {
		cases[name] = proxyCase{newHandler, proxyTestRequest}
	}
	return cases
}

func deleteExecutionRequest() *http.Request {
	path := "/sandboxes/" + proxyTestSandboxID + "/executions/exec-already-finished"
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	req.SetPathValue("id", proxyTestSandboxID)
	req.SetPathValue("exec_id", "exec-already-finished")
	return req
}

// crashingRuntime dies on the nth daemon lookup a request makes. It is the CI
// timeline that broke the first attempt at this fix: a delete that arrived while the
// sandbox was alive, looked it up, and had the guest die before it looked again. The
// lookup is a docker ps and an inspect, so the gap between two of them is wide enough
// for a whole crash.
type crashingRuntime struct {
	*fakeRuntime
	dieOnLook int32
	looks     atomic.Int32
}

func (c *crashingRuntime) DaemonURL(ctx context.Context, id string) (string, error) {
	if c.looks.Add(1) >= c.dieOnLook {
		return "", runnerruntime.ErrSandboxNotRunning
	}
	return c.fakeRuntime.DaemonURL(ctx, id)
}

// Deleting an execution must not wake the sandbox, and above all must not spend the
// one restart report a crash gets. The SDK sends this delete after every command and
// discards the answer, so a crash that lands in that window would be reported to a
// request nobody reads, and the client's next call would meet a sandbox that looks
// healthy and has lost everything it was running.
//
// The 204 is honest rather than a fiction that keeps the report: an execution lives
// only in the guest's memory, so a sandbox that is not running has already lost it.
func TestDeleteExecutionDoesNotWakeOrSpendTheRestartReport(t *testing.T) {
	// A sandbox already down when the delete arrives, and one that goes down while
	// the delete is being served. The two are answered by different halves of the
	// handler — the first by the runner, the second by the daemon it was already
	// proxied to — and what has to hold for both is that neither woke the sandbox,
	// neither reported a restart, and neither looked twice. The second lookup is
	// the whole bug: it is where a crash gets to change an answer already given.
	crashAt := map[string]int32{"before the delete": 1, "during the delete": 2}

	for name, dieOnLook := range crashAt {
		t.Run(name, func(t *testing.T) {
			var daemonHits atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				daemonHits.Add(1)
				writer.WriteHeader(http.StatusNoContent)
			}))
			defer daemon.Close()

			base := &fakeRuntime{daemonURL: daemon.URL, recovered: true}
			rt := &crashingRuntime{fakeRuntime: base, dieOnLook: dieOnLook}
			cfg, rec := proxyTestConfig(), metrics.NewRunnerRecorder(false)

			del := httptest.NewRecorder()
			DeleteExecutionHandler(rt, cfg, rec).ServeHTTP(del, deleteExecutionRequest())

			if del.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204: %s", del.Code, del.Body.String())
			}
			if got := base.ensureCalls.Load(); got != 0 {
				t.Errorf("wakes = %d, want 0: a cleanup delete is not a client asking to use the sandbox", got)
			}
			if got := rt.looks.Load(); got > 1 {
				t.Errorf("daemon lookups = %d, want 1: a second lookup is the window the crash fits into", got)
			}
			if got := del.Header().Get(sandboxproxy.SandboxRestartedHeader); got != "" {
				t.Errorf("%s = %q, want it unset: this delete has no client to report to", sandboxproxy.SandboxRestartedHeader, got)
			}

			// The report is still there for the request that has a client behind it.
			base.daemonErr = runnerruntime.ErrSandboxNotRunning
			exec := httptest.NewRecorder()
			ExecProxyHandler(base, cfg, rec).ServeHTTP(exec, proxyTestRequest())

			if exec.Code != http.StatusConflict {
				t.Fatalf("exec status = %d, want 409: the delete spent the restart report", exec.Code)
			}
		})
	}
}

// A running sandbox has the execution the delete names, so it is proxied like any
// other request.
func TestDeleteExecutionIsProxiedWhenTheSandboxIsRunning(t *testing.T) {
	var daemonHits atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		daemonHits.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()

	rt := &fakeRuntime{daemonURL: daemon.URL}
	rec := httptest.NewRecorder()
	DeleteExecutionHandler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, deleteExecutionRequest())

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", rec.Code, rec.Body.String())
	}
	if got := daemonHits.Load(); got != 1 {
		t.Errorf("daemon hits = %d, want 1", got)
	}
}

func TestDeleteTaskIsProxiedToTheDaemon(t *testing.T) {
	var gotMethod, gotPath string
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotMethod, gotPath = request.Method, request.URL.Path
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer daemon.Close()

	cfg := &config.Config{APIKeys: map[string]struct{}{"k": {}}}
	router := NewRouter(&fakeRuntime{daemonURL: daemon.URL}, cfg, metrics.NewRunnerRecorder(false))
	req := authedRequest(t.Context(), http.MethodDelete, "/sandboxes/"+proxyTestSandboxID+"/tasks/t_1", "")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rr.Code, rr.Body.String())
	}
	if gotMethod != http.MethodDelete || gotPath != "/tasks/t_1" {
		t.Errorf("daemon got %s %s, want DELETE /tasks/t_1", gotMethod, gotPath)
	}
}

// A stopped sandbox has no running task, so the delete does not wake it.
func TestDeleteTaskDoesNotWakeTheSandbox(t *testing.T) {
	rt := &fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotRunning}
	cfg := &config.Config{APIKeys: map[string]struct{}{"k": {}}}
	router := NewRouter(rt, cfg, metrics.NewRunnerRecorder(false))
	req := authedRequest(t.Context(), http.MethodDelete, "/sandboxes/"+proxyTestSandboxID+"/tasks/t_1", "")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	var body struct{ Code, Message string }
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Code != "not_found" || body.Message != "task not running" {
		t.Errorf("body = %s, want the not_found code and the task not running message", rr.Body.String())
	}
	if rr.Header().Get(sandboxproxy.SandboxGoneHeader) != "" {
		t.Error("a stopped sandbox was reported gone")
	}
	if got := rt.ensureCalls.Load(); got != 0 {
		t.Errorf("wakes = %d, want 0", got)
	}
}

func drainRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/"+proxyTestSandboxID+"/drain", nil)
	req.SetPathValue("id", proxyTestSandboxID)
	return req
}

func TestDrainIsProxiedToTheDaemon(t *testing.T) {
	var gotMethod, gotPath string
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotMethod, gotPath = request.Method, request.URL.Path
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()

	cfg := &config.Config{APIKeys: map[string]struct{}{"k": {}}}
	router := NewRouter(&fakeRuntime{daemonURL: daemon.URL}, cfg, metrics.NewRunnerRecorder(false))
	req := authedRequest(t.Context(), http.MethodPost, "/sandboxes/"+proxyTestSandboxID+"/drain", "")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", rr.Code, rr.Body.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/drain" {
		t.Errorf("daemon got %s %s, want POST /drain", gotMethod, gotPath)
	}
}

// A stopped sandbox has no running task, so the drain does not wake it.
func TestDrainDoesNotWakeTheSandbox(t *testing.T) {
	rt := &fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotRunning}
	cfg := &config.Config{APIKeys: map[string]struct{}{"k": {}}}
	router := NewRouter(rt, cfg, metrics.NewRunnerRecorder(false))
	req := authedRequest(t.Context(), http.MethodPost, "/sandboxes/"+proxyTestSandboxID+"/drain", "")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get(sandboxproxy.SandboxGoneHeader) != "" {
		t.Error("a stopped sandbox was reported gone")
	}
	if got := rt.ensureCalls.Load(); got != 0 {
		t.Errorf("wakes = %d, want 0", got)
	}
}

// A drain waits for the tasks of the sandbox, so the time limit of a DELETE
// does not apply to it.
func TestDrainHasNoDeleteTimeLimit(t *testing.T) {
	old := deleteExecutionTimeout
	deleteExecutionTimeout = 50 * time.Millisecond
	t.Cleanup(func() { deleteExecutionTimeout = old })

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		time.Sleep(4 * deleteExecutionTimeout)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()

	rec := httptest.NewRecorder()
	DrainHandler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, drainRequest())

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", rec.Code, rec.Body.String())
	}
}

// drainRoute serves the drain route of a sandbox with its daemon at daemonURL.
func drainRoute(daemonURL string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandboxes/{id}/drain", DrainHandler(&fakeRuntime{daemonURL: daemonURL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)))
	return mux
}

// A drain request with a body gets 400 before the runner calls the daemon. So
// the daemon starts no drain, and no handler waits in it.
func TestDrainRefusesARequestBody(t *testing.T) {
	bodies := map[string]io.Reader{
		"declared length": strings.NewReader("body"),
		// The client sends a body of unknown length in chunks.
		"chunked": io.NopCloser(strings.NewReader("body")),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			var calls, waiting atomic.Int64
			release := make(chan struct{})
			// The daemon does not answer, as for a drain while a task runs.
			daemon := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				waiting.Add(1)
				defer waiting.Add(-1)
				select {
				case <-release:
				case <-request.Context().Done():
				}
			}))
			defer daemon.Close()
			defer close(release)
			runner := httptest.NewServer(drainRoute(daemon.URL))
			defer runner.Close()

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, runner.URL+"/sandboxes/"+proxyTestSandboxID+"/drain", body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := runner.Client().Do(req)
			if err != nil {
				t.Errorf("drain request: %v", err)
			} else {
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest {
					t.Errorf("status = %d, want 400", resp.StatusCode)
				}
			}
			if got := calls.Load(); got != 0 {
				t.Errorf("daemon calls = %d, want 0", got)
			}
			if got := waiting.Load(); got != 0 {
				t.Errorf("handlers that wait in the daemon = %d, want 0", got)
			}
		})
	}
}

// A drain request that http.NewRequest builds with a nil body declares no
// body on HTTP/1 and on HTTP/2, so it reaches the daemon.
func TestDrainWithNoBodyReachesTheDaemon(t *testing.T) {
	for name, enableHTTP2 := range map[string]bool{"HTTP/1": false, "HTTP/2": true} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int64
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writer.WriteHeader(http.StatusNoContent)
			}))
			defer daemon.Close()
			runner := httptest.NewUnstartedServer(drainRoute(daemon.URL))
			runner.EnableHTTP2 = enableHTTP2
			runner.StartTLS()
			defer runner.Close()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, runner.URL+"/sandboxes/"+proxyTestSandboxID+"/drain", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := runner.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			if usesHTTP2 := resp.ProtoMajor == 2; usesHTTP2 != enableHTTP2 {
				t.Fatalf("protocol = %s", resp.Proto)
			}
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("status = %d, want 204", resp.StatusCode)
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("daemon calls = %d, want 1", got)
			}
		})
	}
}

// A daemon's answers are the guest's to choose. Following its redirect would point
// the runner, and on a 307 or 308 the exec body, at anything the runner can reach;
// relaying it would hand the choice to the API and its client.
func TestProxyHandlersRefuseDaemonRedirects(t *testing.T) {
	for name, tc := range proxyCases() {
		for _, code := range []int{301, 302, 303, 307, 308} {
			t.Run(fmt.Sprintf("%s %d", name, code), func(t *testing.T) {
				var targetHits atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					targetHits.Add(1)
				}))
				defer target.Close()

				var daemonHits atomic.Int32
				daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					daemonHits.Add(1)
					http.Redirect(writer, request, target.URL+request.URL.Path, code)
				}))
				defer daemon.Close()

				rec := httptest.NewRecorder()
				tc.handler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, tc.request())

				if rec.Code != http.StatusBadGateway {
					t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
				}
				if loc := rec.Header().Get("Location"); loc != "" {
					t.Errorf("Location relayed: %q", loc)
				}
				var payload struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Error != errDaemonRedirect.Error() {
					t.Errorf("body = %s, want error %q", rec.Body.String(), errDaemonRedirect.Error())
				}
				if got := daemonHits.Load(); got != 1 {
					t.Errorf("daemon hits = %d, want 1", got)
				}
				if got := targetHits.Load(); got != 0 {
					t.Fatalf("redirect target hits = %d, want 0: the redirect was followed", got)
				}
			})
		}
	}
}

// Only the runner may send its signals: the API drops its store row on
// X-Sandbox-Gone, and a client treats X-Sandbox-Restarted as lost state. The
// daemon's status and body still reach the caller.
func TestProxyHandlersStripDaemonSignalHeaders(t *testing.T) {
	const body = `{"error":"sandbox not found"}`
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sandboxproxy.MarkSandboxGone(writer.Header())
		sandboxproxy.MarkSandboxRestarted(writer.Header())
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte(body))
	}))
	defer daemon.Close()

	for name, tc := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.handler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, tc.request())

			if rec.Code != http.StatusNotFound || rec.Body.String() != body {
				t.Fatalf("got %d %q, want the daemon's 404 %q", rec.Code, rec.Body.String(), body)
			}
			for _, header := range []string{sandboxproxy.SandboxGoneHeader, sandboxproxy.SandboxRestartedHeader} {
				if got := rec.Header().Get(header); got != "" {
					t.Errorf("%s = %q relayed from the daemon", header, got)
				}
			}
		})
	}
}

// The daemon runs in the guest, so the fleet key the API puts on every request,
// and anything else a caller set, must stop at the runner. What the daemon may
// see besides Content-Type is what Go's client adds on its own.
func TestProxyHandlersForwardOnlyContentTypeToDaemon(t *testing.T) {
	allowed := map[string]bool{"Content-Type": true, "Content-Length": true, "Accept-Encoding": true, "User-Agent": true}
	for name, tc := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var got, gotTrailer http.Header
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				got, gotTrailer = request.Header.Clone(), request.Trailer.Clone()
				writer.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			req := tc.request()
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "fleet-runner-key")
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			req.Header.Set("X-Injected", "1")
			req.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
			// Trailers only travel on a chunked body. A request with no body
			// stays without one, because a drain refuses a body.
			if req.ContentLength != 0 {
				req.ContentLength = -1
			}
			req.Trailer = http.Header{"X-Injected-Trailer": nil}
			tc.handler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(httptest.NewRecorder(), req)

			if got == nil {
				t.Fatal("request never reached the daemon")
			}
			if ct := got.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			for header, values := range got {
				if !allowed[header] {
					t.Errorf("%s = %q reached the daemon", header, values)
				}
			}
			if len(gotTrailer) != 0 {
				t.Errorf("trailers %v reached the daemon", gotTrailer)
			}
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTrip(req)
}

// http.DefaultTransport takes a proxy from the environment, so a handler that
// fell back to it could send daemon traffic there. Go never proxies loopback,
// where the test daemons listen, so the default transport is swapped for one
// that counts its requests.
func TestProxyHandlersDoNotUseTheDefaultTransport(t *testing.T) {
	for name, tc := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var defaultTransportRequests atomic.Int32
			original := http.DefaultTransport
			http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				defaultTransportRequests.Add(1)
				return original.RoundTrip(req)
			})
			t.Cleanup(func() { http.DefaultTransport = original })

			var daemonHits atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				daemonHits.Add(1)
				response.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = response.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			rec := httptest.NewRecorder()
			tc.handler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, tc.request())

			if got := daemonHits.Load(); got != 1 {
				t.Fatalf("daemon hits = %d, want 1", got)
			}
			if got := defaultTransportRequests.Load(); got != 0 {
				t.Errorf("requests on http.DefaultTransport = %d, want 0", got)
			}
		})
	}
}

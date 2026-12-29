package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// Both 503 paths used to drop the transport error, leaving a client's "daemon
// temporarily unavailable" with nothing on the runner to explain it. The line
// has to carry the sandbox id, so the runtime's own diagnostics for that sandbox
// can be found, and the trace id, so it joins the request event.
func TestProxyHandlersLogWhyTheDaemonWasUnreachable(t *testing.T) {
	// A closed listener's address refuses connections, which is the transport
	// error the daemon proxy produces when the guest cannot be dialed.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	daemonURL := "http://" + listener.Addr().String()
	_ = listener.Close()

	for name, newHandler := range wakingHandlers {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(obs.TraceHandler(slog.NewJSONHandler(&buf, nil))))
			t.Cleanup(func() { slog.SetDefault(previous) })

			handler := newHandler(&fakeRuntime{daemonURL: daemonURL}, proxyTestConfig(), metrics.NewRunnerRecorder(false))
			traceparent := obs.NewTraceparent()
			req := proxyTestRequest()
			req = req.WithContext(obs.WithTraceparent(req.Context(), traceparent))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
			}

			var line map[string]any
			for raw := range bytes.SplitSeq(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
				var event map[string]any
				if json.Unmarshal(raw, &event) != nil {
					continue
				}
				if msg, _ := event["msg"].(string); strings.HasSuffix(msg, ": daemon request failed") {
					line = event
				}
			}
			if line == nil {
				t.Fatalf("no daemon request failed event logged; got:\n%s", buf.String())
			}
			if id := line["sandbox_id"]; id != proxyTestSandboxID {
				t.Errorf("sandbox_id = %v, want %s", id, proxyTestSandboxID)
			}
			if tid := line["trace_id"]; tid != obs.TraceIDOf(traceparent) {
				t.Errorf("trace_id = %v, want %s", tid, obs.TraceIDOf(traceparent))
			}
			if errText, _ := line["err"].(string); !strings.Contains(errText, "connection refused") {
				t.Errorf("err = %q, want the transport error", errText)
			}
		})
	}
}

// A runtime whose sandboxes live on a platform can lose one while its daemon
// URL is still cached. The client must get 404, so that it creates the sandbox
// again, and not a 503 for ever.
func TestProxyHandlersAnswerNotFoundWhenTheRuntimeLostTheSandbox(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	daemonURL := "http://" + listener.Addr().String()
	_ = listener.Close()

	for name, newHandler := range wakingHandlers {
		t.Run(name, func(t *testing.T) {
			for infoErr, wantStatus := range map[error]int{
				runnerruntime.ErrSandboxNotFound:   http.StatusNotFound,
				errors.New("platform unreachable"): http.StatusServiceUnavailable,
				nil:                                http.StatusServiceUnavailable,
			} {
				handler := newHandler(&fakeRuntime{daemonURL: daemonURL, infoErr: infoErr}, proxyTestConfig(), metrics.NewRunnerRecorder(false))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, proxyTestRequest())
				if rec.Code != wantStatus {
					t.Errorf("runtime says %v: status = %d, want %d: %s", infoErr, rec.Code, wantStatus, rec.Body.String())
				}
			}
		})
	}
}

// The API relays these bodies to its client, so the text of the error goes to
// the log alone.
func TestProxyHidesRuntimeErrors(t *testing.T) {
	const detail = "internal detail"
	for name, tc := range map[string]struct {
		rt         *fakeRuntime
		wantStatus int
		wantError  string
	}{
		"the wake fails":           {&fakeRuntime{daemonErr: runnerruntime.ErrSandboxNotRunning, ensureErr: errors.New(detail)}, http.StatusServiceUnavailable, "sandbox start failed"},
		"the daemon lookup fails":  {&fakeRuntime{daemonErr: errors.New(detail)}, http.StatusInternalServerError, "failed to find the sandbox daemon"},
		"the sandbox has no IP":    {&fakeRuntime{daemonErr: fmt.Errorf("%w: %s", runnerruntime.ErrSandboxNetworkUnavailable, detail)}, http.StatusServiceUnavailable, "sandbox temporarily unavailable"},
		"the daemon URL is broken": {&fakeRuntime{daemonURL: "http://[" + detail}, http.StatusInternalServerError, "invalid daemon url"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			rec := httptest.NewRecorder()

			ProxyHandler(tc.rt, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(rec, proxyTestRequest())

			want := `{"error":"` + tc.wantError + `"}`
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != tc.wantStatus || got != want {
				t.Fatalf("got %d body=%s, want %d body=%s", rec.Code, got, tc.wantStatus, want)
			}
			if !strings.Contains(buf.String(), detail) {
				t.Fatalf("log %q does not have the error", buf.String())
			}
		})
	}
}

func TestProxyFailureLogLevel(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx       context.Context
		daemonErr error
		wantLevel string
	}{
		"internal failure":              {context.Background(), errors.New("internal detail"), "ERROR"},
		"internal failure, client gone": {gone, errors.New("internal detail"), "INFO"},
		"no network":                    {context.Background(), runnerruntime.ErrSandboxNetworkUnavailable, "WARN"},
		"no network, client gone":       {gone, runnerruntime.ErrSandboxNetworkUnavailable, "INFO"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			ProxyHandler(&fakeRuntime{daemonErr: tc.daemonErr}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).
				ServeHTTP(httptest.NewRecorder(), proxyTestRequest().WithContext(tc.ctx))

			if logged := buf.String(); strings.Count(logged, "\n") != 1 || !strings.Contains(logged, `"level":"`+tc.wantLevel+`"`) {
				t.Fatalf("log %q, want one line at %s", logged, tc.wantLevel)
			}
		})
	}
}

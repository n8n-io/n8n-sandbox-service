// Tests that the runner sends the extra headers and the path prefix of a
// sandbox daemon's endpoint, never forwards a caller's Authorization, and
// answers a daemon 401 with 502.

package runner

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// headerRuntime is a runtime whose endpoint needs extra headers.
type headerRuntime struct {
	*fakeRuntime
	headers map[string]string
}

func (rt *headerRuntime) FindEndpointHeaders(string) map[string]string { return rt.headers }

func TestProxyHandlersSendEndpointHeadersAndKeepThePathPrefix(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var gotHeader http.Header
			var gotPath string
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				gotHeader, gotPath = request.Header.Clone(), request.URL.EscapedPath()
				writer.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			// Forbidden headers from the endpoint must never win.
			headers := map[string]string{"X-Gateway-Key": "gateway-key", "authorization": "Bearer from-endpoint", "proxy-authorization": "from-endpoint", "Content-Type": "text/evil"}
			rt := &headerRuntime{&fakeRuntime{daemonURL: daemon.URL + "/gateway%2Fa/sandbox-1"}, headers}
			request := proxyCase.request()
			request.Header.Set("X-Gateway-Key", "from-caller")
			request.Header.Set("Authorization", "Bearer from-caller")
			proxyCase.handler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(httptest.NewRecorder(), request)

			if gotHeader.Get("X-Gateway-Key") != "gateway-key" || gotHeader.Get("Authorization") != "Bearer from-endpoint" {
				t.Errorf("headers = %v, want the endpoint's headers, Authorization included", gotHeader)
			}
			if gotHeader.Get("Proxy-Authorization") != "" || gotHeader.Get("Content-Type") == "text/evil" {
				t.Errorf("headers = %v, want the forbidden endpoint headers dropped", gotHeader)
			}
			if wantPath := "/gateway%2Fa/sandbox-1" + strings.TrimPrefix(request.URL.EscapedPath(), "/sandboxes/"+proxyTestSandboxID); gotPath != wantPath {
				t.Errorf("daemon path = %q, want %q", gotPath, wantPath)
			}
		})
	}
}

func TestProxyHandlersNeverForwardTheCallersAuthorization(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var gotAuthorization string
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				gotAuthorization = request.Header.Get("Authorization")
				writer.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			request := proxyCase.request()
			request.Header.Set("Authorization", "Bearer from-caller")
			proxyCase.handler(&fakeRuntime{daemonURL: daemon.URL}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(httptest.NewRecorder(), request)
			if gotAuthorization != "" {
				t.Errorf("Authorization = %q, want none", gotAuthorization)
			}
		})
	}
}

// The API would take a 401 from the runner for a bad API key.
func TestProxyHandlersAnswerADaemon401With502(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				http.Error(writer, "daemon detail", http.StatusUnauthorized)
			}))
			defer daemon.Close()

			recorder := httptest.NewRecorder()
			proxyCase.handler(&headerRuntime{&fakeRuntime{daemonURL: daemon.URL}, map[string]string{"X-Gateway-Key": "wrong"}}, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(recorder, proxyCase.request())
			if recorder.Code != http.StatusBadGateway || strings.Contains(recorder.Body.String(), "daemon detail") {
				t.Errorf("status = %d, body = %s; want 502 without the daemon's answer", recorder.Code, recorder.Body.String())
			}
		})
	}
}

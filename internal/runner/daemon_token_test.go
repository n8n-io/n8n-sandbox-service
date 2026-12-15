// Tests that the runner sends a sandbox's daemon token, and no caller's
// Authorization header, to the daemon.

package runner

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// tokenRuntime is a runtime that gives the daemon token of one sandbox.
type tokenRuntime struct {
	*fakeRuntime
	token string
}

func (rt *tokenRuntime) FindDaemonToken(sandboxID string) (string, bool) {
	return rt.token, sandboxID == proxyTestSandboxID
}

func TestProxyHandlersSendTheDaemonTokenInsteadOfTheCallersAuthorization(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var gotAuthorization string
			daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				gotAuthorization = request.Header.Get("Authorization")
				writer.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer daemon.Close()

			for _, testCase := range []struct {
				runtime runnerruntime.Runtime
				want    string
			}{
				{&tokenRuntime{&fakeRuntime{daemonURL: daemon.URL}, "sandbox-token"}, "Bearer sandbox-token"},
				{&fakeRuntime{daemonURL: daemon.URL}, ""},
			} {
				gotAuthorization = "not called"
				request := proxyCase.request()
				request.Header.Set("Authorization", "Bearer caller-token")
				proxyCase.handler(testCase.runtime, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(httptest.NewRecorder(), request)
				if gotAuthorization != testCase.want {
					t.Errorf("%T: Authorization = %q, want %q", testCase.runtime, gotAuthorization, testCase.want)
				}
			}
		})
	}
}

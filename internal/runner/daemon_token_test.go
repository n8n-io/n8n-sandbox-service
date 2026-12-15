// Tests that the runner sends a sandbox's daemon token, and only that token,
// in the Authorization header of every request it makes to a daemon.

package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// tokenRuntime is a runtime that gives a daemon token for one sandbox.
type tokenRuntime struct {
	*fakeRuntime
	tokensBySandboxID map[string]string
}

func (rt *tokenRuntime) FindDaemonToken(sandboxID string) (string, bool) {
	token, found := rt.tokensBySandboxID[sandboxID]
	return token, found
}

// Whatever Authorization a caller sends, the daemon gets the sandbox's token or nothing.
func TestProxyHandlersSendTheDaemonTokenInsteadOfTheCallersAuthorization(t *testing.T) {
	cases := []struct {
		name              string
		tokensBySandboxID map[string]string
		wantAuthorization string
	}{
		{"token", map[string]string{proxyTestSandboxID: "sandbox-token"}, "Bearer sandbox-token"},
		{"empty token", map[string]string{proxyTestSandboxID: ""}, ""},
		{"no token for the sandbox", map[string]string{"another-sandbox": "other-token"}, ""},
		{"runtime without tokens", nil, ""},
	}
	for _, tokenCase := range cases {
		for name, proxyCase := range proxyCases() {
			t.Run(tokenCase.name+"/"+name, func(t *testing.T) {
				var gotAuthorization []string
				daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					gotAuthorization = request.Header.Values("Authorization")
					writer.Header().Set("Content-Type", "application/x-ndjson")
					_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
				}))
				defer daemon.Close()

				var rt runnerruntime.Runtime = &fakeRuntime{daemonURL: daemon.URL}
				if tokenCase.tokensBySandboxID != nil {
					rt = &tokenRuntime{&fakeRuntime{daemonURL: daemon.URL}, tokenCase.tokensBySandboxID}
				}
				handler := proxyCase.handler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false))
				request := proxyCase.request()
				request.Header.Set("Authorization", "Bearer caller-token")
				handler.ServeHTTP(httptest.NewRecorder(), request)

				if tokenCase.wantAuthorization == "" {
					if len(gotAuthorization) != 0 {
						t.Fatalf("Authorization = %q, want none", gotAuthorization)
					}
					return
				}
				if len(gotAuthorization) != 1 || gotAuthorization[0] != tokenCase.wantAuthorization {
					t.Fatalf("Authorization = %q, want %q", gotAuthorization, tokenCase.wantAuthorization)
				}
			})
		}
	}
}

// The request that resumes an interrupted execution carries the token as well.
func TestExecProxyResumeSendsTheDaemonToken(t *testing.T) {
	const execID = "token-exec-resume"
	var mutex sync.Mutex
	authorizationByMethod := map[string]string{}

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		authorizationByMethod[request.Method] = request.Header.Get("Authorization")
		mutex.Unlock()
		writer.Header().Set("Content-Type", "application/x-ndjson")
		if request.Method == http.MethodPost {
			_, _ = writer.Write([]byte(startedEvent(execID) + "\n"))
			writer.(http.Flusher).Flush()
			conn, _, _ := writer.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
	}))
	defer daemon.Close()

	rt := &tokenRuntime{&fakeRuntime{daemonURL: daemon.URL}, map[string]string{proxyTestSandboxID: "sandbox-token"}}
	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	request := httptest.NewRequest(http.MethodPost, "/sandboxes/"+proxyTestSandboxID+"/executions", strings.NewReader(body))
	request.SetPathValue("id", proxyTestSandboxID)
	request.Header.Set("Authorization", "Bearer caller-token")
	recorder := httptest.NewRecorder()
	ExecProxyHandler(rt, &config.Config{}, metrics.NewRunnerRecorder(false)).ServeHTTP(recorder, request)

	mutex.Lock()
	defer mutex.Unlock()
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		if got := authorizationByMethod[method]; got != "Bearer sandbox-token" {
			t.Errorf("%s Authorization = %q, want the sandbox token", method, got)
		}
	}
}

// Tests that the runner sends the extra headers and the path prefix of a
// sandbox daemon's endpoint, never forwards a caller's Authorization, and
// answers a daemon 401 with 502.

package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// headerRuntime is a runtime whose endpoint needs extra headers.
type headerRuntime struct {
	*fakeRuntime
	headers map[string]string
}

// FindEndpointHeaders answers for the one URL that DaemonURL returns, as a runtime must.
func (rt *headerRuntime) FindEndpointHeaders(_, baseURL string) map[string]string {
	if baseURL != rt.daemonURL {
		return nil
	}
	return rt.headers
}

type fakeEndpoint struct {
	url     string
	headers map[string]string
}

// replaceableEndpointRuntime is a runtime whose endpoint a wake replaces.
type replaceableEndpointRuntime struct {
	*fakeRuntime
	mutex    sync.Mutex
	endpoint fakeEndpoint
	// replaceOnLookup, when set, becomes the endpoint right after the next DaemonURL answers.
	replaceOnLookup *fakeEndpoint
}

func (rt *replaceableEndpointRuntime) replaceEndpoint(endpoint fakeEndpoint) {
	rt.mutex.Lock()
	defer rt.mutex.Unlock()
	rt.endpoint = endpoint
}

func (rt *replaceableEndpointRuntime) DaemonURL(context.Context, string) (string, error) {
	rt.mutex.Lock()
	defer rt.mutex.Unlock()
	answered := rt.endpoint.url
	if rt.replaceOnLookup != nil {
		rt.endpoint, rt.replaceOnLookup = *rt.replaceOnLookup, nil
	}
	return answered, nil
}

func (rt *replaceableEndpointRuntime) FindEndpointHeaders(_, baseURL string) map[string]string {
	rt.mutex.Lock()
	defer rt.mutex.Unlock()
	if baseURL != rt.endpoint.url {
		return nil
	}
	return rt.endpoint.headers
}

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

// A wake replaces the endpoint, so the headers must be those of the URL the
// request uses, even when the endpoint changes between the two reads.
func TestProxyHandlersNeverSendANewEndpointsHeadersToTheOldURL(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			var oldDaemonHits, newDaemonHits atomic.Int32
			var oldDaemonKey atomic.Value
			oldDaemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				oldDaemonHits.Add(1)
				oldDaemonKey.Store(request.Header.Get("X-Gateway-Key"))
				writer.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			}))
			defer oldDaemon.Close()
			newDaemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { newDaemonHits.Add(1) }))
			defer newDaemon.Close()

			rt := &replaceableEndpointRuntime{
				fakeRuntime:     &fakeRuntime{},
				endpoint:        fakeEndpoint{oldDaemon.URL, map[string]string{"X-Gateway-Key": "old-key"}},
				replaceOnLookup: &fakeEndpoint{newDaemon.URL, map[string]string{"X-Gateway-Key": "new-key"}},
			}
			proxyCase.handler(rt, proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(httptest.NewRecorder(), proxyCase.request())

			if oldDaemonHits.Load() != 1 || newDaemonHits.Load() != 0 {
				t.Fatalf("old daemon hits = %d, new daemon hits = %d; want 1, 0", oldDaemonHits.Load(), newDaemonHits.Load())
			}
			if got := oldDaemonKey.Load(); got == "new-key" {
				t.Errorf("the old URL got X-Gateway-Key = %q: the headers of the new endpoint", got)
			}
		})
	}
}

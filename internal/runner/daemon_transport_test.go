// Tests that every runner call to a daemon uses the transport of the runtime,
// or NoProxyTransport when the runtime has none.

package runner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// countingTransport answers each request itself and counts them.
type countingTransport struct {
	requests atomic.Int32
}

func (transport *countingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.requests.Add(1)
	body, status := exitEvent(1)+"\n", http.StatusOK
	if request.Method == http.MethodDelete {
		body, status = "", http.StatusNoContent
	}
	return &http.Response{StatusCode: status, Request: request, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// transportRuntime is a runtime whose daemons have a transport of their own.
type transportRuntime struct {
	*removalRuntime
	transport http.RoundTripper
}

func (rt *transportRuntime) DaemonTransport() http.RoundTripper { return rt.transport }

func newTransportRuntime(transport http.RoundTripper) *transportRuntime {
	return &transportRuntime{&removalRuntime{fakeRuntime: fakeRuntime{daemonURL: "http://daemon.invalid"}}, transport}
}

func TestDaemonTransportIsTheRuntimesOrNoProxyTransport(t *testing.T) {
	own := &countingTransport{}
	if got := daemonTransport(newTransportRuntime(own)); got != http.RoundTripper(own) {
		t.Errorf("runtime with its own transport: got %T", got)
	}
	// A nil transport must not fall back to http.DefaultTransport, which uses the environment's proxy.
	if got := daemonTransport(newTransportRuntime(nil)); got != http.RoundTripper(runnerruntime.NoProxyTransport) {
		t.Errorf("runtime with a nil transport: got %T, want NoProxyTransport", got)
	}
	if got := daemonTransport(&fakeRuntime{}); got != http.RoundTripper(runnerruntime.NoProxyTransport) {
		t.Errorf("runtime without a transport: got %T, want NoProxyTransport", got)
	}
}

func TestEveryRunnerCallToADaemonUsesTheTransportOfTheRuntime(t *testing.T) {
	for name, proxyCase := range proxyCases() {
		t.Run(name, func(t *testing.T) {
			transport := &countingTransport{}
			recorder := httptest.NewRecorder()
			proxyCase.handler(newTransportRuntime(transport), proxyTestConfig(), metrics.NewRunnerRecorder(false)).ServeHTTP(recorder, proxyCase.request())
			if got := transport.requests.Load(); got != 1 {
				t.Errorf("requests through the runtime's transport = %d, want 1 (status %d)", got, recorder.Code)
			}
		})
	}

	t.Run("delete sandbox drain", func(t *testing.T) {
		transport := &countingTransport{}
		response, err := deleteWithGracePeriod(controlContext(t), newDrainControl(newTransportRuntime(transport)), 5)
		if err != nil || !response.GetDrained() || transport.requests.Load() != 1 {
			t.Errorf("DeleteSandbox() = %+v, %v with %d drain requests; want drained, no error, 1", response, err, transport.requests.Load())
		}
	})
}

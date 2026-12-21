package docker

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func TestBifrostRequiresEnabledRunner(t *testing.T) {
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, nil)
	runtime.imagesReady.Store(true)
	if err := runtime.checkCreate("sandbox-id-1234", &CreateOptions{Egress: runnerruntime.EgressBifrost}); err == nil {
		t.Fatal("accepted bifrost without a relay")
	}
}

type captureBifrost func(*http.Request) (*http.Response, error)

func (capture captureBifrost) RoundTrip(request *http.Request) (*http.Response, error) {
	return capture(request)
}

func TestBifrostRelay(t *testing.T) {
	calls := 0
	relay := bifrostHandler(captureBifrost(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.String() != "https://bifrost.n8n.cloud/openai/v1/responses" ||
			request.Host != "bifrost.n8n.cloud" ||
			request.Header.Get("Authorization") != "Bearer test" ||
			request.Header.Get("X-Forwarded-Host") != "" ||
			request.Header.Get("X-Bf-Url") != "" {
			t.Fatal("expected a fixed origin and only inference headers")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: result\n\n"))}, nil
	}))
	for _, target := range []string{
		"/admin", "/openai/v1/responses?url=other", "/openai/v1/%72esponses",
		"https://other.invalid/openai/v1/responses", "/openai/v1/responses",
	} {
		request := httptest.NewRequestWithContext(t.Context(), "POST", target, strings.NewReader("{}"))
		request.Host = "other.invalid"
		request.Header.Set("Authorization", "Bearer test")
		request.Header.Set("X-Forwarded-Host", "other.invalid")
		request.Header.Set("X-Bf-Url", "https://other.invalid")
		recorder := httptest.NewRecorder()
		relay.ServeHTTP(recorder, request)
		if target == "/openai/v1/responses" {
			if recorder.Code != 200 || recorder.Body.String() != "data: result\n\n" {
				t.Fatal("missing response")
			}
		} else if recorder.Code != http.StatusForbidden {
			t.Errorf("accepted %s", target)
		}
	}
	if calls != 1 {
		t.Errorf("upstream calls = %d", calls)
	}
}

func TestBifrostDialPolicy(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "10.0.0.1:443", "169.254.169.254:443", "168.63.129.16:443", "[::1]:443", "1.1.1.1:80", "unresolved:443"} {
		if checkBifrostAddress(t.Context(), "tcp4", address, nil) == nil {
			t.Errorf("allowed %s", address)
		}
	}
	if err := checkBifrostAddress(t.Context(), "tcp4", "1.1.1.1:443", nil); err != nil {
		t.Fatal(err)
	}
}

func TestBifrostMount(t *testing.T) {
	args := dockerContainerCreateArgs(containerSpec{bifrostSocket: "/private/relay.sock", network: runnerNoEgressNetwork}, nil, false)
	if !strings.Contains(strings.Join(args, " "), "--mount type=bind,source=/private/relay.sock,target=/run/bifrost.sock,readonly") {
		t.Fatalf("missing read-only socket mount in %v", args)
	}
}

func TestBifrostStartupFailureKeepsOtherModesAvailable(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/missing")
	backend := &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}}
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{EnableBifrost: true, SandboxImage: "sandbox-image"}, backend)
	runtime.Prepare(t.Context())
	if err := runtime.Ready(t.Context()); err != nil {
		t.Fatalf("runner unavailable: %v", err)
	}
	for _, mode := range []runnerruntime.Egress{runnerruntime.EgressPublic, runnerruntime.EgressNone} {
		if err := runtime.checkCreate("sandbox-id-1234", &CreateOptions{Egress: mode}); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	if err := runtime.checkCreate("sandbox-id-1234", &CreateOptions{Egress: runnerruntime.EgressBifrost}); !errors.Is(err, runnerruntime.ErrBifrostUnsupported) {
		t.Fatalf("bifrost: %v", err)
	}
}

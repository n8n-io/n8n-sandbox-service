package docker

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

type bifrostUpstream struct{ request *http.Request }

func (upstream *bifrostUpstream) RoundTrip(request *http.Request) (*http.Response, error) {
	upstream.request = request
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: result\n\n")),
	}, nil
}

func TestBifrostRelay(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		status         int
	}{
		{http.MethodGet, "/openai/v1/models", http.StatusOK},
		{http.MethodPost, "/openai/v1/responses", http.StatusOK},
		{http.MethodPost, "/openai/v1/chat/completions", http.StatusOK},
		{http.MethodPost, "/anthropic/v1/messages", http.StatusOK},
		{http.MethodGet, "/openai/v1/responses", http.StatusForbidden},
		{http.MethodPost, "/admin", http.StatusForbidden},
		{http.MethodPost, "/openai/v1/responses?url=other", http.StatusForbidden},
		{http.MethodPost, "/openai/v1/%72esponses", http.StatusForbidden},
		{http.MethodPost, "https://other.invalid/openai/v1/responses", http.StatusForbidden},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			upstream := &bifrostUpstream{}
			request := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader("{}"))
			request.Host = "other.invalid"
			request.Header.Set("Authorization", "Bearer test")
			request.Header.Set("X-Forwarded-Host", request.Host)
			request.Header.Set("X-Bf-Url", "https://other.invalid")
			recorder := httptest.NewRecorder()
			bifrostHandler(upstream).ServeHTTP(recorder, request)
			sent := upstream.request
			if recorder.Code != tc.status || (sent != nil) != (tc.status == http.StatusOK) {
				t.Fatalf("status %d, forwarded %v; want %d", recorder.Code, sent != nil, tc.status)
			}
			if sent == nil {
				return
			}
			if sent.Method != tc.method || sent.URL.String() != "https://bifrost.n8n.cloud"+tc.target || sent.Host != "bifrost.n8n.cloud" {
				t.Fatal("wrong upstream destination")
			}
			if sent.Header.Get("Authorization") != "Bearer test" || sent.Header.Get("X-Forwarded-Host") != "" || sent.Header.Get("X-Bf-Url") != "" {
				t.Fatal("unexpected inference headers")
			}
			if deadline, ok := sent.Context().Deadline(); !ok || time.Until(deadline) > bifrostRequestTimeout {
				t.Fatal("missing upstream deadline")
			}
			if recorder.Body.String() != "data: result\n\n" || !recorder.Flushed {
				t.Fatal("missing streamed response")
			}
		})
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

func TestBifrostStartupFailureKeepsOtherModesAvailable(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/missing")
	runtime := newRuntime(&config.Config{SandboxKinds: generalKind}, Config{}, nil)
	if err := runtime.startBifrost(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("relay startup error = %v, want missing temporary directory", err)
	}
	runtime.imagesReady.Store(true)
	for _, mode := range []runnerruntime.Egress{runnerruntime.EgressPublic, runnerruntime.EgressNone} {
		if err := runtime.checkCreate("sandbox-id-1234", &CreateOptions{Egress: mode}); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	if err := runtime.checkCreate("sandbox-id-1234", &CreateOptions{Egress: runnerruntime.EgressBifrost}); !errors.Is(err, runnerruntime.ErrBifrostUnsupported) {
		t.Fatalf("bifrost: %v", err)
	}
}

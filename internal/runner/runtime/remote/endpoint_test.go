package remote

import (
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func TestHealthURLAppendsThePathOnceToABaseURLWithAPrefix(t *testing.T) {
	endpoint, err := parseEndpoint(&pb.DaemonEndpoint{BaseUrl: "https://gateway.example/sandboxes/abc/"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := endpoint.healthURL(), "https://gateway.example/sandboxes/abc/healthz"; got != want {
		t.Errorf("healthURL = %q, want %q", got, want)
	}
}

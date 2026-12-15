// Tests that a daemon given a token requires it on every route.

package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveWithAuthorization(handler http.Handler, method, target, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader("{}"))
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestTokenIsRequiredOnEveryRoute(t *testing.T) {
	handler := NewHandler(DefaultExecConfig())
	handler.token = "daemon-token"
	t.Cleanup(handler.Close)

	routes := []struct{ method, target string }{
		{http.MethodGet, "/healthz"},
		{http.MethodPost, "/executions"},
		{http.MethodGet, "/executions/unknown"},
		{http.MethodPost, "/volumes/mount"},
		{http.MethodGet, "/files"},
		{http.MethodGet, "/no-such-route"},
	}
	for _, route := range routes {
		for _, authorization := range []string{"", "Bearer wrong", "daemon-token"} {
			recorder := serveWithAuthorization(handler, route.method, route.target, authorization)
			if recorder.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with %q: status = %d, want 401", route.method, route.target, authorization, recorder.Code)
			}
		}
	}

	recorder := serveWithAuthorization(handler, http.MethodGet, "/healthz", "")
	var body errorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Code != http.StatusUnauthorized || body.Error == "" {
		t.Errorf("body = %q, want the error shape with code 401", recorder.Body.String())
	}
	if recorder.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want Bearer", recorder.Header().Get("WWW-Authenticate"))
	}
	if recorder.Header().Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", recorder.Header().Get("Content-Type"))
	}

	if recorder := serveWithAuthorization(handler, http.MethodGet, "/healthz", "Bearer daemon-token"); recorder.Code != http.StatusOK {
		t.Errorf("/healthz with the token: status = %d, want 200", recorder.Code)
	}
}

func TestWithoutATokenNothingIsRequired(t *testing.T) {
	handler := NewHandler(DefaultExecConfig())
	t.Cleanup(handler.Close)
	if recorder := serveWithAuthorization(handler, http.MethodGet, "/healthz", ""); recorder.Code != http.StatusOK {
		t.Errorf("/healthz: status = %d, want 200", recorder.Code)
	}
}

// A guest daemon that still holds root serves /volumes/mount, and only to a
// caller with the token.
func TestTokenIsRequiredForTheVolumeMountWhileRoot(t *testing.T) {
	sys := newFakeSys()
	handler := newRootHandler(t, sys)
	handler.token = "daemon-token"

	if recorder := serveWithAuthorization(handler, http.MethodPost, "/volumes/mount", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("mount without the token: status = %d, want 401", recorder.Code)
	}
	if recorder := serveWithAuthorization(handler, http.MethodGet, "/healthz", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("/healthz without the token: status = %d, want 401", recorder.Code)
	}
	requireCalls(t, sys)

	request := httptest.NewRequest(http.MethodPost, "/volumes/mount", strings.NewReader(volumesBody(t, oneVolume)))
	request.Header.Set("Authorization", "Bearer daemon-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("mount with the token: status = %d: %s", recorder.Code, recorder.Body.String())
	}
	requireCalls(t, sys, "flush /dev/vdb", "mkdir /mnt/a", "mount /dev/vdb /mnt/a", "drop root")
}

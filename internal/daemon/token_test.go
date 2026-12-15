package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func serveWithAuthorization(handler http.Handler, method, target, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// With a token every route needs it, the root-phase volume mount included.
// Without one, nothing is required.
func TestTokenIsRequiredOnEveryRoute(t *testing.T) {
	sys := newFakeSys()
	rootHandler := newRootHandler(t, sys)
	rootHandler.token = "daemon-token"
	plainHandler := NewHandler(DefaultExecConfig())
	plainHandler.token = "daemon-token"
	t.Cleanup(plainHandler.Close)

	for _, handler := range []*Handler{plainHandler, rootHandler} {
		for _, route := range []struct{ method, target string }{
			{http.MethodGet, "/healthz"}, {http.MethodPost, "/executions"}, {http.MethodPost, "/volumes/mount"}, {http.MethodGet, "/no-such-route"},
		} {
			for _, authorization := range []string{"", "Bearer wrong"} {
				recorder := serveWithAuthorization(handler, route.method, route.target, authorization)
				if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("WWW-Authenticate") != "Bearer" {
					t.Errorf("%s %s with %q: status %d, WWW-Authenticate %q; want 401 and Bearer", route.method, route.target, authorization, recorder.Code, recorder.Header().Get("WWW-Authenticate"))
				}
			}
		}
		if recorder := serveWithAuthorization(handler, http.MethodGet, "/healthz", "Bearer daemon-token"); recorder.Code != http.StatusOK {
			t.Errorf("/healthz with the token: status = %d, want 200", recorder.Code)
		}
	}
	requireCalls(t, sys)

	noTokenHandler := NewHandler(DefaultExecConfig())
	t.Cleanup(noTokenHandler.Close)
	if recorder := serveWithAuthorization(noTokenHandler, http.MethodGet, "/healthz", ""); recorder.Code != http.StatusOK {
		t.Errorf("/healthz without a token set: status = %d, want 200", recorder.Code)
	}
}

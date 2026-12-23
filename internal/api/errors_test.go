package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/store"
)

func TestSanitizeErrorStripsSandboxPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "merged path",
			in:   "open /var/sandboxes/9d7744a7-7866-4f77-9b63-c4f95c970876/merged/etc/passwd: no such file",
			want: "open /etc/passwd: no such file",
		},
		{
			name: "upper path",
			in:   "stat /var/sandboxes/9d7744a7-7866-4f77-9b63-c4f95c970876/upper/tmp/file: permission denied",
			want: "stat /tmp/file: permission denied",
		},
		{
			name: "work path",
			in:   "rename /var/sandboxes/9d7744a7-7866-4f77-9b63-c4f95c970876/work/work: invalid argument",
			want: "rename /work: invalid argument",
		},
		{
			name: "socket path",
			in:   "timeout waiting for daemon socket at /var/sandboxes/9d7744a7-7866-4f77-9b63-c4f95c970876/socket/daemon.sock",
			want: "timeout waiting for daemon socket at /daemon.sock",
		},
		{
			name: "sandbox prefix replacement",
			in:   "open /sandbox/tmp/out.txt: permission denied",
			want: "open /tmp/out.txt: permission denied",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sanitizeError(tc.in)
			if got != tc.want {
				t.Fatalf("sanitizeError() = %q, want %q", got, tc.want)
			}
		})
	}
}

// assertErrorHidden checks that rr answers code with exactly message, and that
// a traced log event has detail, the text of the error.
func assertErrorHidden(t *testing.T, rr *httptest.ResponseRecorder, events []map[string]any, code int, message, detail string) {
	t.Helper()
	var body APIError
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	if rr.Code != code || body.Error != message {
		t.Fatalf("got %d body=%s, want %d with error %q", rr.Code, rr.Body.String(), code, message)
	}
	for _, event := range events {
		if logged, _ := event["error"].(string); strings.Contains(logged, detail) && event["trace_id"] != nil {
			return
		}
	}
	t.Fatalf("no traced log event with %q in %v", detail, events)
}

func TestWriteInternalErrorLogLevel(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for wantLevel, ctx := range map[string]context.Context{"ERROR": context.Background(), "INFO": gone} {
		logs := captureLogs(t)
		request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

		writeInternalError(httptest.NewRecorder(), request, http.StatusInternalServerError, "failed", errors.New("internal detail"))

		if events := logs(); len(events) != 1 || events[0]["level"] != wantLevel {
			t.Fatalf("log events = %v, want one at %s", events, wantLevel)
		}
	}
}

func TestCreateSandboxHidesInternalError(t *testing.T) {
	const detail = "internal detail"
	for _, tc := range []struct {
		name      string
		runnerErr error
		storeErr  error
		want      string
	}{
		{name: "runner create", runnerErr: status.Error(codes.Internal, detail), want: "failed to create sandbox"},
		{name: "runner refusal", runnerErr: status.Error(codes.FailedPrecondition, detail), want: "runner does not support the requested sandbox or volumes"},
		{name: "store record", storeErr: errors.New(detail), want: "failed to store sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			router, _ := newCodeTestGateway(t, &fakeSandboxControl{createErr: tc.runnerErr}, func(sandboxStore store.SandboxStore) store.SandboxStore {
				if tc.storeErr == nil {
					return sandboxStore
				}
				return createErrStore{SandboxStore: sandboxStore, err: tc.storeErr}
			})

			rr := postCreateSandbox(t, router, "admin-key", "")

			assertErrorHidden(t, rr, logs(), http.StatusInternalServerError, tc.want, detail)
		})
	}
}

func TestRoutesHideStoreErrors(t *testing.T) {
	router, sandboxStore := newTestGateway(t, "admin-key")
	// Every query of a closed store fails.
	if err := sandboxStore.(io.Closer).Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	const id = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		method, path, body, want string
	}{
		{method: http.MethodGet, path: "/sandboxes", want: "failed to list sandboxes"},
		{method: http.MethodPost, path: "/sandboxes", body: `{"id":"` + id + `"}`, want: "failed to read the sandbox"},
		{method: http.MethodGet, path: "/sandboxes/" + id, want: "failed to read the sandbox"},
		{method: http.MethodDelete, path: "/sandboxes/" + id, want: "failed to read the sandbox"},
		{method: http.MethodGet, path: "/sandboxes/" + id + "/files", want: "failed to read the sandbox"},
		{method: http.MethodPost, path: "/code/sandboxes", body: codeCreateBody, want: "failed to create sandbox"},
		{method: http.MethodDelete, path: "/code/sandboxes/" + id, want: "failed to delete sandbox"},
		{method: http.MethodDelete, path: "/code/sandboxes/names/scope-1", want: "failed to list the sandboxes of the name"},
		{method: http.MethodPost, path: "/code/sandboxes/" + id + "/tasks", want: "failed to read the sandbox"},
		{method: http.MethodGet, path: "/admin/tenants", want: "failed to list tenants"},
		{method: http.MethodPost, path: "/admin/tenants", want: "failed to create tenant"},
		{method: http.MethodPost, path: "/admin/tenants", body: `{"create_key":false}`, want: "failed to create tenant"},
		{method: http.MethodGet, path: "/admin/tenants/" + id, want: "failed to read the tenant"},
		{method: http.MethodPatch, path: "/admin/tenants/" + id, body: `{"max_sandboxes":1}`, want: "failed to read the tenant"},
		{method: http.MethodDelete, path: "/admin/tenants/" + id, want: "failed to read the tenant"},
		{method: http.MethodGet, path: "/admin/tenants/" + id + "/keys", want: "failed to read the tenant"},
		{method: http.MethodPost, path: "/admin/tenants/" + id + "/keys", want: "failed to read the tenant"},
		{method: http.MethodDelete, path: "/admin/tenants/" + id + "/keys/" + id, want: "failed to read the api key"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			logs := captureLogs(t)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("X-Api-Key", "admin-key")
			rr := httptest.NewRecorder()

			router.ServeHTTP(rr, req)

			assertErrorHidden(t, rr, logs(), http.StatusInternalServerError, tc.want, "database is closed")
		})
	}
	t.Run("tenant key lookup", func(t *testing.T) {
		logs := captureLogs(t)

		rr := postCreateSandbox(t, router, "sbk_0000000000000000", "")

		assertErrorHidden(t, rr, logs(), http.StatusInternalServerError, "auth lookup failed", "database is closed")
	})
}

func TestRoutesHideRunnerErrors(t *testing.T) {
	const detail = "internal detail"
	fake := &fakeSandboxControl{}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	var general SandboxResponse
	if err := json.Unmarshal(postCreateSandbox(t, router, "admin-key", "").Body.Bytes(), &general); err != nil {
		t.Fatalf("decode: %v", err)
	}
	codeID := createCodeSandboxForTest(t, router, "admin-key")
	fake.failDeletes(status.Error(codes.Internal, detail))

	for _, tc := range []struct {
		method, path, want string
		code               int
	}{
		{method: http.MethodDelete, path: "/sandboxes/" + general.ID, code: http.StatusBadGateway, want: "failed to delete container"},
		{method: http.MethodDelete, path: "/code/sandboxes/" + codeID, code: http.StatusBadGateway, want: "failed to delete sandbox"},
		{method: http.MethodDelete, path: "/code/sandboxes/names/scope-1", code: http.StatusBadGateway, want: "failed to delete sandbox"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			logs := captureLogs(t)
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("X-Api-Key", "admin-key")
			rr := httptest.NewRecorder()

			router.ServeHTTP(rr, req)

			assertErrorHidden(t, rr, logs(), tc.code, tc.want, detail)
		})
	}

	t.Run("delete of an idle code sandbox on create", func(t *testing.T) {
		idle := mustGet(t, sandboxStore, codeID)
		if err := sandboxStore.Delete(codeID); err != nil {
			t.Fatalf("delete record: %v", err)
		}
		idle.LastActiveAt = time.Now().Add(-2 * time.Hour).Unix()
		if err := sandboxStore.Create(idle); err != nil {
			t.Fatalf("save idle record: %v", err)
		}
		logs := captureLogs(t)

		rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)

		assertErrorHidden(t, rr, logs(), http.StatusBadGateway, "failed to delete idle sandbox", detail)
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestRunnerProxyHidesConnectionError(t *testing.T) {
	logs := captureLogs(t)
	unreachable := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("internal detail")
	})
	proxy := newRunnerReverseProxy(&url.URL{Scheme: "http", Host: "runner"}, "", unreachable, nil)
	rr := httptest.NewRecorder()

	LoggingMiddleware(proxy).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/files", nil))

	assertErrorHidden(t, rr, logs(), http.StatusServiceUnavailable, "runner unavailable", "internal detail")
}

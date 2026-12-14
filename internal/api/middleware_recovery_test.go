package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryMiddlewareRethrowsAbortHandler(t *testing.T) {
	handler := RecoveryMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	recovered := recoverPanic(func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/executions", nil))
	})

	if recovered != http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value by identity.
		t.Fatalf("expected http.ErrAbortHandler panic, got %v", recovered)
	}
}

func TestRecoveryMiddlewareWritesErrorBeforeResponseStarts(t *testing.T) {
	handler := RecoveryMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		panic("boom")
	}))

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/executions", nil))

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d", http.StatusInternalServerError, rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "internal server error") {
		t.Fatalf("expected internal server error body, got %q", rr.Body.String())
	}
}

func TestRecoveryMiddlewareLogsStack(t *testing.T) {
	logs := captureLogs(t)

	handler := RecoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/executions", nil))

	events := logs()
	if len(events) != 1 {
		t.Fatalf("got %d log events, want one", len(events))
	}
	stack, _ := events[0]["stack"].(string)
	if !strings.Contains(stack, "TestRecoveryMiddlewareLogsStack") {
		t.Fatalf("expected the panicking handler in the stack field, got %q", stack)
	}
}

func TestRecoveryMiddlewareAbortsAfterResponseStarts(t *testing.T) {
	handler := RecoveryMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/x-ndjson")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("{\"type\":\"exit\"}\n"))
		panic("boom")
	}))

	rr := httptest.NewRecorder()
	recovered := recoverPanic(func() {
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/executions", nil))
	})

	if recovered != http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value by identity.
		t.Fatalf("expected http.ErrAbortHandler panic, got %v", recovered)
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rr.Code)
	}
	if strings.Contains(rr.Body.String(), "internal server error") {
		t.Fatalf("unexpected error appended to response body: %q", rr.Body.String())
	}
}

func recoverPanic(fn func()) (recovered any) {
	defer func() {
		recovered = recover()
	}()
	fn()
	return nil
}

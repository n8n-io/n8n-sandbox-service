package codedaemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDaemonHealth(t *testing.T) {
	daemon := New(Config{})
	for addr, want := range map[string]int{"127.0.0.1:123": 403, "[::1]:123": 403, "invalid": 403, "192.0.2.1:123": 200} {
		request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		request.RemoteAddr = addr
		recorder := httptest.NewRecorder()
		daemon.Handler().ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Errorf("health from %s: status = %d, want %d", addr, recorder.Code, want)
		}
	}
}

func TestDaemonShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- New(Config{AllowLocalClients: true}).serve(ctx, listener) }()
	client := &http.Client{Timeout: time.Second}
	res, err := client.Get("http://" + listener.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDaemonRequiresItsToken(t *testing.T) {
	const remote, local = "192.0.2.1:123", "127.0.0.1:123"
	for _, testCase := range []struct {
		method, path, remoteAddr, token, authorization string
		want                                           int
	}{
		{http.MethodGet, "/healthz", remote, "", "", http.StatusOK},
		{http.MethodGet, "/healthz", remote, "daemon-token", "", http.StatusUnauthorized},
		{http.MethodGet, "/healthz", remote, "daemon-token", "Bearer wrong", http.StatusUnauthorized},
		{http.MethodGet, "/healthz", remote, "daemon-token", "Bearer daemon-token", http.StatusOK},
		{http.MethodPost, "/tasks", remote, "daemon-token", "", http.StatusUnauthorized},
		{http.MethodGet, "/no-such-route", remote, "daemon-token", "", http.StatusUnauthorized},
		// The token check runs before the local-client check, which still applies.
		{http.MethodGet, "/healthz", local, "daemon-token", "Bearer daemon-token", http.StatusForbidden},
		{http.MethodGet, "/healthz", local, "daemon-token", "", http.StatusUnauthorized},
	} {
		request := httptest.NewRequest(testCase.method, testCase.path, nil)
		request.RemoteAddr = testCase.remoteAddr
		request.Header.Set("Authorization", testCase.authorization)
		recorder := httptest.NewRecorder()
		New(Config{Token: testCase.token}).Handler().ServeHTTP(recorder, request)
		if recorder.Code != testCase.want || (testCase.want == http.StatusUnauthorized) != (recorder.Header().Get("WWW-Authenticate") == "Bearer") {
			t.Errorf("%s %s from %s, token %q, %q: status %d, WWW-Authenticate %q; want %d", testCase.method, testCase.path, testCase.remoteAddr, testCase.token, testCase.authorization, recorder.Code, recorder.Header().Get("WWW-Authenticate"), testCase.want)
		}
	}
}

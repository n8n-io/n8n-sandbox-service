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
	handler := New(Config{Token: "daemon-token"}).Handler()
	for _, testCase := range []struct {
		name, method, path, authorization, remoteAddr string
		want                                          int
	}{
		{"no header", http.MethodGet, "/healthz", "", "192.0.2.1:123", http.StatusUnauthorized},
		{"wrong token", http.MethodGet, "/healthz", "Bearer wrong", "192.0.2.1:123", http.StatusUnauthorized},
		{"raw token without scheme", http.MethodGet, "/healthz", "daemon-token", "192.0.2.1:123", http.StatusUnauthorized},
		{"unknown route", http.MethodGet, "/no-such-route", "", "192.0.2.1:123", http.StatusUnauthorized},
		{"task route", http.MethodPost, "/tasks", "", "192.0.2.1:123", http.StatusUnauthorized},
		{"cancel route", http.MethodDelete, "/tasks/t_1", "", "192.0.2.1:123", http.StatusUnauthorized},
		{"output route", http.MethodGet, "/tasks/t_1/outputs/a.txt", "", "192.0.2.1:123", http.StatusUnauthorized},
		{"token", http.MethodGet, "/healthz", "Bearer daemon-token", "192.0.2.1:123", http.StatusOK},
		{"token from a local client", http.MethodGet, "/healthz", "Bearer daemon-token", "127.0.0.1:123", http.StatusForbidden},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, nil)
			request.RemoteAddr = testCase.remoteAddr
			if testCase.authorization != "" {
				request.Header.Set("Authorization", testCase.authorization)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != testCase.want {
				t.Fatalf("status = %d, want %d", recorder.Code, testCase.want)
			}
			if challenge := recorder.Header().Get("WWW-Authenticate"); (testCase.want == http.StatusUnauthorized) != (challenge == "Bearer") {
				t.Fatalf("WWW-Authenticate = %q on status %d", challenge, recorder.Code)
			}
		})
	}
}

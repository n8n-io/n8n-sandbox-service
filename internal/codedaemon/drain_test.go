package codedaemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// startDrain sends a drain request and returns a channel that gets the status
// of the answer, or 0 when the request fails.
func startDrain(ctx context.Context, client *http.Client, url string) <-chan int {
	status := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url+"/", nil)
		if err != nil {
			status <- 0
			return
		}
		res, err := client.Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = res.Body.Close()
		status <- res.StatusCode
	}()
	return status
}

func expectDrained(t *testing.T, status <-chan int) {
	t.Helper()
	select {
	case got := <-status:
		if got != http.StatusNoContent {
			t.Fatalf("drain status = %d, want 204", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not answer")
	}
}

func awaitDraining(t *testing.T, daemon *Daemon) {
	t.Helper()
	isDraining := func() bool {
		daemon.gate.mu.Lock()
		defer daemon.gate.mu.Unlock()
		return daemon.gate.draining
	}
	for start := time.Now(); !isDraining(); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the daemon did not start to drain")
		}
	}
}

// expectTaskRefused sends a task that would run on a free lane. It fails
// unless the daemon answers 410 and keeps no state for the task.
func expectTaskRefused(t *testing.T, daemon *Daemon, client *http.Client, url, id string) {
	t.Helper()
	req := taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, nil)
	res, err := client.Post(url+"/tasks", req.Header.Get("Content-Type"), req.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var rejection taskRejection
	if err := json.NewDecoder(res.Body).Decode(&rejection); err != nil || res.StatusCode != http.StatusGone || rejection.Code != "draining" {
		t.Fatalf("task on a draining daemon = %d %+v, %v; want 410 with code draining", res.StatusCode, rejection, err)
	}
	daemon.tasks.mu.Lock()
	defer daemon.tasks.mu.Unlock()
	if _, reserved := daemon.tasks.tasksByID[id]; reserved {
		t.Fatalf("task %s was admitted on a draining daemon", id)
	}
}

func expectDone(t *testing.T, dec *json.Decoder) {
	t.Helper()
	var event decodedEvent
	if err := decodeSkippingHeartbeats(dec, &event); err != nil || event.Type != "done" {
		t.Fatalf("event = %+v, %v; want done", event, err)
	}
}

func TestTaskGateDrainsWhenLastTaskRequestLeaves(t *testing.T) {
	gate := newTaskGate()
	for range 2 {
		if !gate.enterUnlessDraining() {
			t.Fatal("a gate that does not drain refused a task request")
		}
	}
	first, second := gate.drain(), gate.drain()
	if gate.enterUnlessDraining() {
		t.Fatal("a draining gate let a task request in")
	}
	gate.leave()
	select {
	case <-first:
		t.Fatal("the gate drained while a task request was in progress")
	default:
	}
	gate.leave()
	for _, drained := range []<-chan struct{}{first, second, gate.drain()} {
		select {
		case <-drained:
		default:
			t.Fatal("the gate did not drain when the last task request left")
		}
	}
}

func TestTaskGateWithoutTaskRequestDrainsAtOnce(t *testing.T) {
	select {
	case <-newTaskGate().drain():
	default:
		t.Fatal("a gate with no task request in progress did not drain")
	}
}

// The source guard covers the drain, so code in the sandbox cannot start one.
func TestDrainRefusesLocalClients(t *testing.T) {
	daemon := New(Config{})
	request := httptest.NewRequest(http.MethodDelete, "/", nil)
	request.RemoteAddr = "127.0.0.1:123"
	recorder := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("drain from a local client: status = %d, want 403", recorder.Code)
	}
	if !daemon.gate.enterUnlessDraining() {
		t.Fatal("a local client started a drain")
	}
}

// The drain route is the root path only. A DELETE to another path starts no
// drain.
func TestDrainRouteMatchesTheRootOnly(t *testing.T) {
	for _, path := range []string{"/tasks", "/drain", "/tasks/a/outputs"} {
		daemon := New(Config{AllowLocalClients: true})
		recorder := httptest.NewRecorder()
		daemon.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, path, nil))
		if recorder.Code != http.StatusNotFound && recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE %s: status = %d, want 404 or 405", path, recorder.Code)
		}
		if !daemon.gate.enterUnlessDraining() {
			t.Fatalf("DELETE %s started a drain", path)
		}
	}
}

// A drain refuses new tasks and lets the running task finish. It answers when
// that task has ended, and so does a second drain.
func TestDrainWaitsForRunningTask(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 2})
	srv := httptest.NewServer(daemon.Handler())
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 10 * time.Second}
	running := beginTask(t, client, srv.URL, "finish-on-cancel")

	first := startDrain(t.Context(), client, srv.URL)
	awaitDraining(t, daemon)
	second := startDrain(t.Context(), client, srv.URL)
	expectTaskRefused(t, daemon, client, srv.URL, "late")
	select {
	case status := <-first:
		t.Fatalf("the drain answered %d while a task was running", status)
	case <-time.After(50 * time.Millisecond):
	}

	cancelTask(t, client, srv.URL, "finish-on-cancel")
	expectDone(t, running)
	expectDrained(t, first)
	expectDrained(t, second)
	expectDrained(t, startDrain(t.Context(), client, srv.URL))
	expectTaskRefused(t, daemon, client, srv.URL, "later")
}

// The request of a drain ends when its caller leaves. The daemon stays
// draining.
func TestDrainContinuesWhenCallerLeaves(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 2})
	handler := daemon.Handler()
	drainRequestEnded := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		handler.ServeHTTP(writer, request)
		if request.URL.Path == "/" {
			drainRequestEnded <- struct{}{}
		}
	}))
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 10 * time.Second}
	running := beginTask(t, client, srv.URL, "finish-on-cancel")

	ctx, leave := context.WithCancel(t.Context())
	abandoned := startDrain(ctx, client, srv.URL)
	awaitDraining(t, daemon)
	leave()
	select {
	case <-drainRequestEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain request did not end when its caller left")
	}
	if status := <-abandoned; status != 0 {
		t.Fatalf("the abandoned drain answered %d", status)
	}
	expectTaskRefused(t, daemon, client, srv.URL, "late")

	cancelTask(t, client, srv.URL, "finish-on-cancel")
	expectDone(t, running)
	expectDrained(t, startDrain(t.Context(), client, srv.URL))
}

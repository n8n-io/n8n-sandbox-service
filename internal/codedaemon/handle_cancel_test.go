package codedaemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func beginTask(t *testing.T, client *http.Client, url, id string) *json.Decoder {
	t.Helper()
	req := taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, nil)
	res, err := client.Post(url+"/tasks", req.Header.Get("Content-Type"), req.Body)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	dec := json.NewDecoder(res.Body)
	var event decodedEvent
	if err := dec.Decode(&event); err != nil || event.Type != "accepted" {
		t.Fatalf("accepted = %+v, %v", event, err)
	}
	return dec
}

func cancelTask(t *testing.T, client *http.Client, url, id string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, url+"/tasks/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("delete status = %d", res.StatusCode)
	}
}

func healthStatus(t *testing.T, client *http.Client, url string) int {
	t.Helper()
	res, err := client.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// runTask runs a task to its terminal event and returns that event.
func runTask(t *testing.T, client *http.Client, url, id string) decodedEvent {
	t.Helper()
	req := taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, nil)
	res, err := client.Post(url+"/tasks", req.Header.Get("Content-Type"), req.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	dec := json.NewDecoder(res.Body)
	var event decodedEvent
	for event.Type == "" || event.Type == "accepted" || event.Type == "heartbeat" {
		if err := dec.Decode(&event); err != nil {
			t.Fatalf("task %s: %v", id, err)
		}
	}
	return event
}

func currentWorker(daemon *Daemon) *worker {
	daemon.supervisor.workerMu.Lock()
	defer daemon.supervisor.workerMu.Unlock()
	return daemon.supervisor.worker
}

func expectStreamEnd(t *testing.T, dec *json.Decoder, code string) {
	t.Helper()
	var event decodedEvent
	if err := decodeSkippingHeartbeats(dec, &event); err != nil || event.Type != "error" || event.Code != code {
		t.Fatalf("event = %+v, %v; want error code %q", event, err, code)
	}
	if err := dec.Decode(&event); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not finish: %v", err)
	}
}

func TestCancelBetweenRegistrationAndDispatch(t *testing.T) {
	daemon := testDaemon(t, Config{})
	task, err := daemon.tasks.reserve(taskSpec{TaskID: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	defer task.end()
	execution, err := daemon.supervisor.register(t.Context(), task.id, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.close()
	cancel := func() int {
		response := httptest.NewRecorder()
		daemon.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/tasks/"+task.id, nil))
		return response.Code
	}
	if status := cancel(); status != http.StatusNotFound {
		t.Fatalf("before dispatch: status = %d", status)
	}
	select {
	case <-execution.cancelRequested:
		t.Fatal("cancelled an undispatched task")
	default:
	}
	task.dispatched()
	if status := cancel(); status != http.StatusAccepted || !task.outputDeletionRequested() {
		t.Fatalf("after dispatch: status = %d, deletion = %t", status, task.outputDeletionRequested())
	}
	select {
	case <-execution.cancelRequested:
	default:
		t.Fatal("did not cancel a dispatched task")
	}
}

func TestCancelConfirmedKeepsRuntime(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 3})
	srv := httptest.NewServer(daemon.Handler())
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: cancelGrace + 5*time.Second}
	sibling := beginTask(t, client, srv.URL, "pending")
	dec := beginTask(t, client, srv.URL, "cooperative")
	cancelTask(t, client, srv.URL, "cooperative")
	expectStreamEnd(t, dec, "cancelled")

	if status := healthStatus(t, client, srv.URL); status != http.StatusOK {
		t.Fatalf("healthz status = %d after a confirmed cancel, want 200", status)
	}
	if event := runTask(t, client, srv.URL, "no-outputs"); event.Type != "done" {
		t.Fatalf("task after a confirmed cancel = %+v, want done", event)
	}
	cancelTask(t, client, srv.URL, "pending")
	expectStreamEnd(t, sibling, "cancelled")
	if currentWorker(daemon).isStopped() {
		t.Fatal("the runtime stopped after a confirmed cancel")
	}
}

func TestCancelWithoutReplyKillsRuntime(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 3})
	srv := httptest.NewServer(daemon.Handler())
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: cancelGrace + 5*time.Second}
	sibling := beginTask(t, client, srv.URL, "pending")
	dec := beginTask(t, client, srv.URL, "hang")
	cancelTask(t, client, srv.URL, "hang")
	expectStreamEnd(t, dec, "cancelled")
	expectStreamEnd(t, sibling, "crashed")

	select {
	case <-currentWorker(daemon).done:
	case <-time.After(5 * time.Second):
		t.Fatal("the runtime did not exit")
	}
	if status := healthStatus(t, client, srv.URL); status != http.StatusServiceUnavailable {
		t.Fatalf("healthz status = %d after the runtime was killed, want 503", status)
	}
	if event := runTask(t, client, srv.URL, "late"); event.Type != "error" || event.Code != "crashed" {
		t.Fatalf("task after the runtime was killed = %+v, want crashed", event)
	}
}

func TestCancelUnknownTask(t *testing.T) {
	daemon := testDaemon(t, Config{})
	recorder := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/tasks/unknown", nil))
	var body taskRejection
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil || recorder.Code != http.StatusNotFound || body.Code != "not_found" {
		t.Fatalf("status = %d, body = %+v, %v", recorder.Code, body, err)
	}
}

func TestCancelFinishedTaskRemovesOutputsAfterPublication(t *testing.T) {
	daemon := testDaemon(t, Config{})
	handler := daemon.Handler()
	deleteStatus := func(id string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/tasks/"+id, nil))
		return recorder.Code
	}
	if code := deleteStatus("unknown"); code != http.StatusNotFound {
		t.Fatalf("unknown task status = %d", code)
	}
	task, err := daemon.tasks.reserve(taskSpec{TaskID: "publishing"})
	if err != nil {
		t.Fatal(err)
	}
	if code := deleteStatus("publishing"); code != http.StatusNotFound {
		t.Fatalf("undispatched task status = %d", code)
	}
	task.dispatched()
	// The handler has not published the outputs yet, so it must remove them.
	if code := deleteStatus("publishing"); code != http.StatusAccepted {
		t.Fatalf("publishing task status = %d", code)
	}
	if !task.beginPublication() {
		t.Fatal("the handler was not told to remove the outputs")
	}
	task.end()
	if code := deleteStatus("publishing"); code != http.StatusNoContent {
		t.Fatalf("finished task status = %d", code)
	}
}

func TestCancelDuringPublicationWaitsForTerminalEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		daemon := New(Config{})
		task, err := daemon.tasks.reserve(taskSpec{TaskID: "publishing"})
		if err != nil {
			t.Fatal(err)
		}
		task.dispatched()
		task.beginPublication()

		status := make(chan int, 1)
		go func() {
			response := httptest.NewRecorder()
			daemon.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/tasks/"+task.id, nil))
			status <- response.Code
		}()
		synctest.Wait()
		select {
		case code := <-status:
			t.Fatalf("DELETE returned %d before publication ended", code)
		default:
		}

		task.end()
		if code := <-status; code != http.StatusNoContent {
			t.Fatalf("DELETE status after publication = %d, want 204", code)
		}
	})
}

func TestCancelDuringPublicationStopsOnContextCancellation(t *testing.T) {
	daemon := testDaemon(t, Config{})
	handler := daemon.Handler()
	task, err := daemon.tasks.reserve(taskSpec{TaskID: "publishing"})
	if err != nil {
		t.Fatal(err)
	}
	task.dispatched()
	if task.beginPublication() {
		t.Fatal("deletion reported although no DELETE was sent")
	}
	deleteStatus := func(ctx context.Context) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/tasks/publishing", nil))
		return recorder.Code
	}
	// A DELETE that waits for the terminal event ends with its context, for
	// example at daemon shutdown. A DELETE that does not wait answers 204.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if code := deleteStatus(ended); code != http.StatusServiceUnavailable {
		t.Fatalf("status before the terminal event = %d, want 503", code)
	}
	task.end() // The handler has sent the terminal event.
	if code := deleteStatus(t.Context()); code != http.StatusNoContent {
		t.Fatalf("status after the terminal event = %d, want 204", code)
	}
}

func TestCancelBeforePublicationSkipsRetention(t *testing.T) {
	// The outputs do not fit, so retaining them would fail with output_limit.
	daemon := testDaemon(t, Config{RetainedBytes: 1})
	task, err := daemon.tasks.reserve(taskSpec{TaskID: "cancelled"})
	if err != nil {
		t.Fatal(err)
	}
	task.dispatched()
	if task.requestDelete() != deleteDeferred {
		t.Fatal("deletion not recorded")
	}
	dir := t.TempDir()
	for _, name := range []string{"in", "out"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	taskRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer taskRoot.Close()
	root, err := taskRoot.OpenRoot("out")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	done := newDoneEvent("cancelled", json.RawMessage(`null`), []outputEntry{{Path: "a", Size: 10}})
	event, retained := daemon.publishOutcome(task, dir, taskRoot, root, done)
	got, isDone := event.(doneEvent)
	if retained || !isDone || len(got.Outputs) != 0 || got.OutputExpiresAt != nil {
		t.Fatalf("event = %+v, retained = %v; want done without outputs", event, retained)
	}
	if _, err := os.Stat(filepath.Join(dir, "in")); err != nil {
		t.Fatalf("inputs touched although retention was skipped: %v", err)
	}
}

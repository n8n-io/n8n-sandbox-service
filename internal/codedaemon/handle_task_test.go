package codedaemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStreamFlushesThroughTerminal(t *testing.T) {
	daemon := testDaemon(t, Config{})
	srv := httptest.NewServer(daemon.Handler())
	defer srv.Close()
	client := &http.Client{Timeout: 2 * heartbeatInterval}
	req := taskRequest(t, `{"taskId":"quiet","timeoutMs":60000}`, nil)
	res, err := client.Post(srv.URL+"/tasks", req.Header.Get("Content-Type"), req.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("unexpected response: %s %v", res.Status, res.Header)
	}
	dec := json.NewDecoder(res.Body)
	for _, want := range []string{"accepted", "heartbeat", "done"} {
		var event decodedEvent
		if err := dec.Decode(&event); err != nil || event.Type != want || event.TaskID != "quiet" {
			t.Fatalf("event = %+v, %v; want %q", event, err, want)
		}
		if strings.Contains(string(event.Result), "raw-runtime-") {
			t.Fatalf("unexpected runtime logs in event: %+v", event)
		}
	}
	if err := dec.Decode(new(decodedEvent)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected exactly one terminal event, got %v", err)
	}
	recorder := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(recorder, taskRequest(t, `{"taskId":"quiet","timeoutMs":60000}`, nil))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d", recorder.Code)
	}
}

func TestFailedRuntimeStartupReleasesTaskResources(t *testing.T) {
	daemon := testDaemon(t, Config{RuntimeCommand: []string{filepath.Join(t.TempDir(), "missing")}})
	for range 2 {
		response := httptest.NewRecorder()
		daemon.Handler().ServeHTTP(response, taskRequest(t, `{"taskId":"retry","timeoutMs":60000}`, nil))
		finishTask(t, json.NewDecoder(response.Body), "crashed")
		entries, err := os.ReadDir(daemon.cfg.WorkDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 || len(daemon.lanes) != 0 {
			t.Fatalf("after failed startup: files = %v, occupied lanes = %daemon", entries, len(daemon.lanes))
		}
	}
}

func TestRejectedUploadReleasesLaneAndID(t *testing.T) {
	daemon := testDaemon(t, Config{Limits: Limits{InputBytes: 10}})
	handler := daemon.Handler()
	for _, tc := range []struct {
		files  map[string]string
		status int
	}{
		{map[string]string{"bin/0": "01234567890"}, http.StatusRequestEntityTooLarge},
		{nil, http.StatusOK},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, taskRequest(t, `{"taskId":"retry","timeoutMs":60000}`, tc.files))
		if recorder.Code != tc.status {
			t.Fatalf("status = %d, want %d: %s", recorder.Code, tc.status, recorder.Body.String())
		}
	}
}

type readDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *readDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestRejectedUploadKeepsReadDeadline(t *testing.T) {
	daemon := testDaemon(t, Config{})
	if _, err := daemon.tasks.reserve(taskSpec{TaskID: "duplicate"}); err != nil {
		t.Fatal(err)
	}
	recorder := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	daemon.Handler().ServeHTTP(recorder, taskRequest(t, `{"taskId":"duplicate","timeoutMs":60000}`, nil))
	if recorder.Code != http.StatusConflict || recorder.deadline.IsZero() {
		t.Fatalf("status = %d, read deadline = %v", recorder.Code, recorder.deadline)
	}
}

func TestCooperativeDisconnectDoesNotCancelSibling(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 2})
	srv := httptest.NewServer(daemon.Handler())
	// On a test failure, unblock any detached handler before closing the server.
	defer srv.Close()
	defer daemon.Close()
	client := &http.Client{Timeout: 2 * heartbeatInterval}
	start := func(ctx context.Context, id string) *json.Decoder {
		t.Helper()
		upload := taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, nil)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/tasks", upload.Body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = upload.Header
		req.ContentLength = upload.ContentLength
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		dec := json.NewDecoder(res.Body)
		var event decodedEvent
		if err := dec.Decode(&event); err != nil || event.Type != "accepted" {
			t.Fatalf("first event = %+v, %v", event, err)
		}
		return dec
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start(ctx, "cooperative")
	other := start(t.Context(), "other")
	cancel()
	for {
		var event decodedEvent
		if err := other.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "heartbeat" {
			continue
		}
		if event.Type != "done" {
			t.Fatalf("other task's terminal event = %+v", event)
		}
		break
	}
}

func TestShutdownEndsOpenStreamWithTerminalEvent(t *testing.T) {
	daemon := testDaemon(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewUnstartedServer(daemon.Handler())
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	defer daemon.Close()
	req := taskRequest(t, `{"taskId":"quiet","timeoutMs":60000}`, nil)
	req.RequestURI = ""
	req.URL, _ = url.Parse(srv.URL + "/tasks")
	res, err := (&http.Client{Timeout: 2 * heartbeatInterval}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	dec := json.NewDecoder(res.Body)
	var event decodedEvent
	if err := dec.Decode(&event); err != nil || event.Type != "accepted" {
		t.Fatalf("first event = %+v, %v", event, err)
	}
	// Shut down like serve: cancel the requests, then stop the runtime.
	cancel()
	daemon.Close()
	for event.Type == "accepted" || event.Type == "heartbeat" {
		event = decodedEvent{}
		if err := dec.Decode(&event); err != nil {
			t.Fatalf("stream ended without a terminal event: %v", err)
		}
	}
	// The request context ends first, so the watcher cancels the task.
	if event.Type != "error" || event.Code != "cancelled" {
		t.Fatalf("terminal event = %+v", event)
	}
}

// decodedEvent holds the fields of any task event, for tests that read a stream.
type decodedEvent struct {
	Type      string          `json:"type"`
	TaskID    string          `json:"taskId"`
	Result    json.RawMessage `json:"result"`
	Outputs   []outputEntry   `json:"outputs"`
	Code      string          `json:"code"`
	Message   string          `json:"message"`
	UserError json.RawMessage `json:"userError"`

	OutputExpiresAt *time.Time `json:"outputExpiresAt"`
}

// decodeSkippingHeartbeats reads the next event that is not a heartbeat.
func decodeSkippingHeartbeats(dec *json.Decoder, event *decodedEvent) error {
	for {
		if err := dec.Decode(event); err != nil || event.Type != "heartbeat" {
			return err
		}
	}
}

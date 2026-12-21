package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
)

func startedEvent(execID string) string {
	return fmt.Sprintf(`{"seq":0,"type":"started","exec_id":%s}`, strconv.Quote(execID))
}

func stdoutEvent(sequence uint64, data string) string {
	return fmt.Sprintf(`{"seq":%d,"type":"stdout","data":%s}`, sequence, strconv.Quote(data))
}

func exitEvent(sequence uint64) string {
	return fmt.Sprintf(`{"seq":%d,"type":"exit","exit_code":0,"success":true,"execution_time_ms":10,"timed_out":false,"killed":false}`, sequence)
}

func parseNDJSON(body []byte) []ndjsonEvent {
	var events []ndjsonEvent
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		var ev ndjsonEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err == nil {
			events = append(events, ev)
		}
	}
	return events
}

type errorWriter struct {
	err error
}

func (w errorWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestExecEventPrefix(t *testing.T) {
	t.Parallel()

	seq, typ, err := execEventPrefix([]byte(stdoutEvent(12, "hello\n") + "\n"))
	if err != nil {
		t.Fatalf("expected valid prefix, got error: %v", err)
	}
	if seq != 12 {
		t.Fatalf("expected seq 12, got %d", seq)
	}
	if typ != "stdout" {
		t.Fatalf("expected stdout type, got %s", typ)
	}
}

func TestExecEventPrefixErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		line    string
		wantErr string
	}{
		{
			name:    "missing seq prefix",
			line:    `{"type":"stdout"}` + "\n",
			wantErr: "missing",
		},
		{
			name:    "invalid seq",
			line:    `{"seq":nope,"type":"stdout"}` + "\n",
			wantErr: "parse seq",
		},
		{
			name:    "missing type prefix",
			line:    `{"seq":1,"data":"hello"}` + "\n",
			wantErr: "missing",
		},
		{
			name:    "unterminated type",
			line:    `{"seq":1,"type":"stdout` + "\n",
			wantErr: "unterminated type",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := execEventPrefix([]byte(tt.line))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestStreamNDJSONReturnsReadError(t *testing.T) {
	t.Parallel()

	var lastSeq *uint64
	var dst bytes.Buffer
	completed, err := streamNDJSON(strings.NewReader(startedEvent("exec-no-newline")), &dst, func() {}, &lastSeq)

	if completed {
		t.Fatal("expected stream not to complete")
	}
	if !errors.Is(err, errExecStreamRead) {
		t.Fatalf("expected read error, got %v", err)
	}
	if lastSeq != nil {
		t.Fatalf("expected lastSeq to remain nil, got %d", *lastSeq)
	}
	if dst.Len() != 0 {
		t.Fatalf("expected no partial event to be written, got %q", dst.String())
	}
}

func TestStreamNDJSONReturnsWriteError(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("write failed")
	var lastSeq *uint64
	completed, err := streamNDJSON(strings.NewReader(startedEvent("exec-write")+"\n"), errorWriter{err: writeErr}, func() {}, &lastSeq)

	if completed {
		t.Fatal("expected stream not to complete")
	}
	if !errors.Is(err, errExecStreamWrite) {
		t.Fatalf("expected stream write error, got %v", err)
	}
	if !errors.Is(err, writeErr) {
		t.Fatalf("expected original write error, got %v", err)
	}
	if lastSeq == nil || *lastSeq != 0 {
		t.Fatalf("expected lastSeq 0, got %v", lastSeq)
	}
}

func TestStreamNDJSONReturnsPrefixError(t *testing.T) {
	t.Parallel()

	var lastSeq *uint64
	var dst bytes.Buffer
	completed, err := streamNDJSON(strings.NewReader(`{"type":"stdout"}`+"\n"), &dst, func() {}, &lastSeq)

	if completed {
		t.Fatal("expected stream not to complete")
	}
	if !errors.Is(err, errExecEventPrefix) {
		t.Fatalf("expected event prefix error, got %v", err)
	}
	if lastSeq != nil {
		t.Fatalf("expected lastSeq to remain nil, got %d", *lastSeq)
	}
	if dst.Len() != 0 {
		t.Fatalf("expected malformed event not to be written, got %q", dst.String())
	}
}

func FuzzStreamNDJSON(fuzz *testing.F) {
	fuzz.Add([]byte(startedEvent("exec-fuzz") + "\n" + stdoutEvent(1, "hello\n") + "\n" + exitEvent(2) + "\n"))
	fuzz.Add([]byte(`{"seq":nope,"type":"stdout"}` + "\n"))
	fuzz.Add([]byte(`{"seq":1,"type":"stdout`))
	fuzz.Fuzz(func(t *testing.T, input []byte) {
		_, _, _ = execEventPrefix(input)

		var lastSeq *uint64
		var dst bytes.Buffer
		_, _ = streamNDJSON(bytes.NewReader(input), &dst, func() {}, &lastSeq)

		// Whole lines from the start of the input: each line written is the line read.
		written := dst.Bytes()
		if !bytes.HasPrefix(input, written) || (len(written) > 0 && written[len(written)-1] != '\n') {
			t.Fatalf("wrote %q from input %q", written, input)
		}
	})
}

func TestExecProxyHappyPath(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-happy"
	lines := strings.Join([]string{
		startedEvent(execID),
		stdoutEvent(1, "hello\n"),
		exitEvent(2),
	}, "\n") + "\n"

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/x-ndjson")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(lines))
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseNDJSON(rec.Body.Bytes())
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %s", len(events), rec.Body.String())
	}
	if events[0].Type != "started" {
		t.Fatalf("expected started, got %s", events[0].Type)
	}
	if events[1].Type != "stdout" {
		t.Fatalf("expected stdout, got %s", events[1].Type)
	}
	if events[2].Type != "exit" {
		t.Fatalf("expected exit, got %s", events[2].Type)
	}

	if xid := rec.Header().Get("X-Exec-Id"); xid != execID {
		t.Fatalf("expected X-Exec-Id=%s, got %s", execID, xid)
	}
}

func TestExecProxyRejectsOversizedBody(t *testing.T) {
	t.Parallel()

	var daemonCalls atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		daemonCalls.Add(1)
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := `{"command":"` + strings.Repeat("x", execMaxJSONBodyBytes) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("expected request body too large error, got %s", rec.Body.String())
	}
	if calls := daemonCalls.Load(); calls != 0 {
		t.Fatalf("expected daemon not to be called, got %d calls", calls)
	}
}

func TestExecProxyStreamsLargeEvent(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-large-event"
	largeData := strings.Repeat("x", 128*1024)
	lines := strings.Join([]string{
		startedEvent(execID),
		stdoutEvent(1, largeData),
		exitEvent(2),
	}, "\n") + "\n"

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/x-ndjson")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(lines))
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(largeData)) {
		t.Fatal("expected large stdout event to be forwarded")
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"type":"exit"`)) {
		t.Fatal("expected exit event to be forwarded")
	}
}

func TestExecProxyOneRetry(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-retry"

	var getCalls atomic.Int32

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost && request.URL.Path == "/executions" {
			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(startedEvent(execID) + "\n"))
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			// Close the connection by hijacking — simulates TCP drop.
			hj, ok := writer.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijack")
				return
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}

		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/executions/") {
			getCalls.Add(1)
			after := request.URL.Query().Get("after")
			if after != "0" {
				t.Errorf("expected after=0, got %s", after)
			}

			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			lines := stdoutEvent(1, "hello\n") + "\n" + exitEvent(2) + "\n"
			_, _ = writer.Write([]byte(lines))
			return
		}
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseNDJSON(rec.Body.Bytes())
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %s", len(events), rec.Body.String())
	}
	if events[0].Type != "started" {
		t.Errorf("event[0]: expected started, got %s", events[0].Type)
	}
	if events[1].Type != "stdout" {
		t.Errorf("event[1]: expected stdout, got %s", events[1].Type)
	}
	if events[2].Type != "exit" {
		t.Errorf("event[2]: expected exit, got %s", events[2].Type)
	}

	if calls := getCalls.Load(); calls != 1 {
		t.Errorf("expected 1 resume GET call, got %d", calls)
	}
}

// The sandbox stops, so the stream breaks. A wake by another request replaces the
// endpoint. The resume keeps to the URL and the headers the stream began with.
func TestExecProxyResumeKeepsTheURLAndHeadersOfTheStream(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-endpoint-replaced"

	var newDaemonHits atomic.Int32
	newDaemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { newDaemonHits.Add(1) }))
	defer newDaemon.Close()

	var mutex sync.Mutex
	var postKey, resumeKey string
	var resumeCalls int
	rt := &replaceableEndpointRuntime{fakeRuntime: &fakeRuntime{}}
	oldDaemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		writer.Header().Set("Content-Type", "application/x-ndjson")
		if request.Method == http.MethodPost {
			postKey = request.Header.Get("X-Gateway-Key")
			_, _ = writer.Write([]byte(startedEvent(execID) + "\n"))
			writer.(http.Flusher).Flush()
			rt.replaceEndpoint(fakeEndpoint{newDaemon.URL, map[string]string{"X-Gateway-Key": "new-key"}})
			conn, _, _ := writer.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		resumeCalls++
		resumeKey = request.Header.Get("X-Gateway-Key")
		_, _ = writer.Write([]byte(stdoutEvent(1, "hello\n") + "\n" + exitEvent(2) + "\n"))
	}))
	defer oldDaemon.Close()
	rt.endpoint = fakeEndpoint{oldDaemon.URL, map[string]string{"X-Gateway-Key": "old-key"}}

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()
	ExecProxyHandler(rt, &config.Config{}, metrics.NewRunnerRecorder(false)).ServeHTTP(rec, req)

	mutex.Lock()
	defer mutex.Unlock()
	if events := parseNDJSON(rec.Body.Bytes()); len(events) != 3 || resumeCalls != 1 {
		t.Fatalf("events = %d, resume calls = %d; want 3 events from one resume on the old URL: %s", len(events), resumeCalls, rec.Body.String())
	}
	if postKey != "old-key" || resumeKey != "old-key" {
		t.Errorf("X-Gateway-Key of the first request = %q, of the resume = %q; want old-key for both", postKey, resumeKey)
	}
	if hits := newDaemonHits.Load(); hits != 0 {
		t.Errorf("new daemon hits = %d, want 0", hits)
	}
}

func TestExecProxyResumeWithoutAfterBeforeFirstEvent(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-retry-before-started"

	var getCalls atomic.Int32

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost && request.URL.Path == "/executions" {
			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			hj, ok := writer.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not support Hijack")
				return
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}

		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/executions/") {
			getCalls.Add(1)
			if _, ok := request.URL.Query()["after"]; ok {
				t.Errorf("expected resume before first event to omit after, got %s", request.URL.RawQuery)
			}

			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			lines := strings.Join([]string{
				startedEvent(execID),
				stdoutEvent(1, "hello\n"),
				exitEvent(2),
			}, "\n") + "\n"
			_, _ = writer.Write([]byte(lines))
			return
		}
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseNDJSON(rec.Body.Bytes())
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %s", len(events), rec.Body.String())
	}
	if events[0].Type != "started" {
		t.Fatalf("expected first event to be started, got %s", events[0].Type)
	}
	if calls := getCalls.Load(); calls != 1 {
		t.Errorf("expected 1 resume GET call, got %d", calls)
	}
}

func TestExecProxyRetriesExhausted(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-exhaust"

	var mu sync.Mutex
	var postCalls, getCalls int

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		if request.Method == http.MethodPost {
			postCalls++
		} else {
			getCalls++
		}
		mu.Unlock()

		if request.Method == http.MethodPost && request.URL.Path == "/executions" {
			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(startedEvent(execID) + "\n"))
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			hj, ok := writer.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}

		// Resume GET also disconnects immediately.
		hj, ok := writer.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseNDJSON(rec.Body.Bytes())
	if len(events) != 1 {
		t.Fatalf("expected 1 event (started only), got %d: %s", len(events), rec.Body.String())
	}
	if events[0].Type != "started" {
		t.Errorf("expected started event, got %s", events[0].Type)
	}

	mu.Lock()
	defer mu.Unlock()
	if getCalls < 1 {
		t.Errorf("expected at least 1 resume attempt, got %d", getCalls)
	}
}

func TestExecProxyExecIDPropagation(t *testing.T) {
	t.Parallel()

	t.Run("generated", func(t *testing.T) {
		t.Parallel()
		var receivedExecID string
		daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var body execRequestBody
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}
			receivedExecID = body.ExecID

			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(startedEvent(body.ExecID) + "\n" + exitEvent(1) + "\n"))
		}))
		defer daemon.Close()

		handler := ExecProxyHandler(
			&fakeRuntime{daemonURL: daemon.URL},
			&config.Config{},
			metrics.NewRunnerRecorder(false),
		)

		req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(`{"command":"echo hi"}`))
		req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		xid := rec.Header().Get("X-Exec-Id")
		if xid == "" {
			t.Fatal("expected X-Exec-Id header to be set")
		}
		if receivedExecID == "" {
			t.Fatal("expected daemon to receive exec_id")
		}
		if xid != receivedExecID {
			t.Fatalf("X-Exec-Id (%s) != daemon exec_id (%s)", xid, receivedExecID)
		}
	})

	t.Run("explicit", func(t *testing.T) {
		t.Parallel()
		const explicitID = "my-explicit-exec-id"
		var receivedExecID string

		daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var body execRequestBody
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}
			receivedExecID = body.ExecID

			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(startedEvent(body.ExecID) + "\n" + exitEvent(1) + "\n"))
		}))
		defer daemon.Close()

		handler := ExecProxyHandler(
			&fakeRuntime{daemonURL: daemon.URL},
			&config.Config{},
			metrics.NewRunnerRecorder(false),
		)

		body := fmt.Sprintf(`{"command":"echo hi","exec_id":"%s"}`, explicitID)
		req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
		req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		xid := rec.Header().Get("X-Exec-Id")
		if xid != explicitID {
			t.Fatalf("expected X-Exec-Id=%s, got %s", explicitID, xid)
		}
		if receivedExecID != explicitID {
			t.Fatalf("expected daemon to receive exec_id=%s, got %s", explicitID, receivedExecID)
		}
	})
}

func TestExecProxyAlreadyCompletedOnResume(t *testing.T) {
	t.Parallel()
	const execID = "test-exec-completed"

	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost && request.URL.Path == "/executions" {
			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(startedEvent(execID) + "\n"))
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			hj, ok := writer.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}

		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/executions/") {
			writer.Header().Set("Content-Type", "application/x-ndjson")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(exitEvent(1) + "\n"))
			return
		}
	}))
	defer daemon.Close()

	handler := ExecProxyHandler(
		&fakeRuntime{daemonURL: daemon.URL},
		&config.Config{},
		metrics.NewRunnerRecorder(false),
	)

	body := fmt.Sprintf(`{"command":"echo hello","exec_id":"%s"}`, execID)
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/550e8400-e29b-41d4-a716-446655440000/executions", strings.NewReader(body))
	req.SetPathValue("id", "550e8400-e29b-41d4-a716-446655440000")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseNDJSON(rec.Body.Bytes())
	if len(events) != 2 {
		t.Fatalf("expected 2 events (started + exit), got %d: %s", len(events), rec.Body.String())
	}
	if events[0].Type != "started" {
		t.Errorf("event[0]: expected started, got %s", events[0].Type)
	}
	if events[1].Type != "exit" {
		t.Errorf("event[1]: expected exit, got %s", events[1].Type)
	}
}

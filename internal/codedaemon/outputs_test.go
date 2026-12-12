package codedaemon

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// finishTask reads the terminal event and checks that the stream ends after it.
func finishTask(t *testing.T, dec *json.Decoder, code string) decodedEvent {
	t.Helper()
	var event decodedEvent
	if err := decodeSkippingHeartbeats(dec, &event); err != nil {
		t.Fatal(err)
	}
	if code == "" && event.Type != "done" || code != "" && (event.Type != "error" || event.Code != code) {
		t.Fatalf("terminal = %+v, want code %q", event, code)
	}
	if err := dec.Decode(new(decodedEvent)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected end of stream after terminal event, got %v", err)
	}
	return event
}

func TestDownloadAndDeleteOutputsWithoutReusingTaskID(t *testing.T) {
	daemon := testDaemon(t, Config{})
	handler := daemon.Handler()
	const spec = `{"taskId":"outputs","timeoutMs":60000,"inlineResultMaxBytes":1}`
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, taskRequest(t, spec, nil))
	dec := json.NewDecoder(recorder.Body)
	var ack decodedEvent
	if err := dec.Decode(&ack); err != nil || ack.Type != "accepted" {
		t.Fatalf("accepted = %+v, %v", ack, err)
	}
	done := finishTask(t, dec, "")
	if done.OutputExpiresAt == nil || !done.OutputExpiresAt.After(time.Now()) || string(done.Result) != "null" || len(done.Outputs) != 1 {
		t.Fatalf("invalid outputs metadata: %+v", done)
	}
	const path = "/tasks/outputs/outputs/result.json"
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"outputs"`) {
		t.Fatalf("download status %d, body %q", recorder.Code, recorder.Body.String())
	}
	for range 2 {
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/tasks/outputs", nil))
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("cleanup status = %d", recorder.Code)
		}
	}
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("download after cleanup status = %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, taskRequest(t, spec, nil))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("duplicate after cleanup status = %d", recorder.Code)
	}
}

func TestOutputExpiryLeavesOpenDownloadReadable(t *testing.T) {
	store := outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: 3}
	defer store.close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte("123"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	expires, err := store.add("task", dir, root, []outputEntry{{Path: "result.json", Size: 3}}, 500*time.Millisecond)
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	file, size := store.open("task", "result.json")
	if file == nil || size != 3 {
		t.Fatal("could not open download")
	}
	defer store.endDownload(file)
	<-time.After(time.Until(expires))
	if expiredFile, _ := store.open("task", "result.json"); expiredFile != nil {
		expiredFile.Close()
		t.Fatal("new download opened after expiry")
	}
	for deadline := time.Now().Add(time.Second); ; {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired files not removed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if data, err := io.ReadAll(file); err != nil || string(data) != "123" {
		t.Fatalf("open download interrupted: %q, %v", data, err)
	}
}

func TestTaskOutputRetentionCapacity(t *testing.T) {
	daemon := testDaemon(t, Config{RetainedBytes: 128})
	handler := daemon.Handler()
	submit := func(id, code string) decodedEvent {
		t.Helper()
		recorder := httptest.NewRecorder()
		inputs := map[string]string{"bin/0": strings.Repeat("x", 80)}
		handler.ServeHTTP(recorder, taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, inputs))
		dec := json.NewDecoder(recorder.Body)
		var ack decodedEvent
		if err := dec.Decode(&ack); err != nil || ack.Type != "accepted" {
			t.Fatalf("accepted = %+v, %v", ack, err)
		}
		return finishTask(t, dec, code)
	}
	download := func(id string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/tasks/"+id+"/outputs/result.json", nil))
		return recorder.Code
	}

	submit("first", "")
	if event := submit("full", "output_limit"); !hasResult(event) {
		t.Fatalf("output_limit event has no inline result: %+v", event)
	}
	if code := download("first"); code != http.StatusOK {
		t.Fatalf("unexpired output download status = %d", code)
	}

	// Simulate an elapsed expiry time whose timer callback has not run yet.
	daemon.outputs.mu.Lock()
	first := daemon.outputs.outputsByTaskID["first"]
	first.timer.Stop()
	first.expiresAt = time.Now().Add(-time.Second)
	daemon.outputs.mu.Unlock()

	submit("after_expiry", "")
	if _, err := os.Stat(first.dir); !os.IsNotExist(err) {
		t.Fatalf("expired directory still present: stat error = %v", err)
	}
	if code := download("after_expiry"); code != http.StatusOK {
		t.Fatalf("new output download status = %d", code)
	}

	daemon.outputs.close()
	if event := submit("shutdown", "crashed"); event.Message != "daemon shut down before retaining outputs" || !hasResult(event) {
		t.Fatalf("shutdown event = %+v", event)
	}
}

func TestTaskWithoutOutputsSkipsRetention(t *testing.T) {
	daemon := testDaemon(t, Config{})
	daemon.outputs.close() // A store that keeps nothing must not fail the task.
	recorder := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(recorder, taskRequest(t, `{"taskId":"no-outputs","timeoutMs":60000}`, nil))
	dec := json.NewDecoder(recorder.Body)
	var ack decodedEvent
	if err := dec.Decode(&ack); err != nil || ack.Type != "accepted" {
		t.Fatalf("accepted = %+v, %v", ack, err)
	}
	if done := finishTask(t, dec, ""); done.OutputExpiresAt != nil || len(done.Outputs) != 0 {
		t.Fatalf("done = %+v", done)
	}
}

func hasResult(event decodedEvent) bool {
	return len(event.Result) > 0 && string(event.Result) != "null"
}

// addOutputsOfSize asks the store to keep an output set with one file,
// result.json, of the given size.
func addOutputsOfSize(t *testing.T, store *outputStore, id string, size int64) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "result.json"), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.add(id, dir, root, []outputEntry{{Path: "result.json", Size: size}}, time.Minute); err != nil {
		_ = root.Close()
		return err
	}
	return nil
}

func isClosed(signal <-chan struct{}) bool {
	select {
	case <-signal:
		return true
	default:
		return false
	}
}

// A store that shuts down keeps no outputs, so a caller of whenEmpty goes on.
func TestOutputStoreSignalsEmptyWhenClosed(t *testing.T) {
	store := outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: 3}
	defer store.close()
	if err := addOutputsOfSize(t, &store, "kept", 3); err != nil {
		t.Fatal(err)
	}
	emptied := store.whenEmpty()
	if isClosed(emptied) {
		t.Fatal("the store signalled empty while it kept outputs")
	}
	store.close()
	if !isClosed(emptied) {
		t.Fatal("the closed store did not signal empty")
	}
}

// A download that is in progress when its outputs go away counts until it
// ends.
func TestOutputStoreSignalsEmptyWhenLastDownloadEnds(t *testing.T) {
	store := outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: 3}
	defer store.close()
	if err := addOutputsOfSize(t, &store, "kept", 3); err != nil {
		t.Fatal(err)
	}
	file, _ := store.open("kept", "result.json")
	if file == nil {
		t.Fatal("could not open download")
	}
	store.remove("kept")
	emptied := store.whenEmpty()
	wasClosed := isClosed(emptied)
	store.endDownload(file)
	if wasClosed {
		t.Fatal("the store signalled empty while a download was in progress")
	}
	if !isClosed(emptied) {
		t.Fatal("the store did not signal empty when the download ended")
	}
}

// add removes the expired outputs to make room. If the new outputs still do
// not fit, the store keeps no outputs.
func TestOutputStoreSignalsEmptyWhenAddRemovesLastOutputs(t *testing.T) {
	store := outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: 3}
	defer store.close()
	if err := addOutputsOfSize(t, &store, "expired", 3); err != nil {
		t.Fatal(err)
	}
	// Simulate an elapsed expiry time whose timer callback has not run.
	store.mu.Lock()
	expired := store.outputsByTaskID["expired"]
	expired.timer.Stop()
	expired.expiresAt = time.Now().Add(-time.Second)
	store.mu.Unlock()

	emptied := store.whenEmpty()
	if err := addOutputsOfSize(t, &store, "large", 4); !errors.Is(err, errOutputRetentionLimit) {
		t.Fatalf("add of outputs above the limit: %v, want errOutputRetentionLimit", err)
	}
	if !isClosed(emptied) {
		t.Fatal("the store did not signal empty when add removed its last outputs")
	}
}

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
	d := testDaemon(t, Config{})
	h := d.Handler()
	const spec = `{"taskId":"outputs","timeoutMs":60000,"inlineResultMaxBytes":1}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, taskRequest(t, spec, nil))
	dec := json.NewDecoder(w.Body)
	var ack decodedEvent
	if err := dec.Decode(&ack); err != nil || ack.Type != "accepted" {
		t.Fatalf("accepted = %+v, %v", ack, err)
	}
	done := finishTask(t, dec, "")
	if done.OutputExpiresAt == nil || !done.OutputExpiresAt.After(time.Now()) || string(done.Result) != "null" || len(done.Outputs) != 1 {
		t.Fatalf("invalid outputs metadata: %+v", done)
	}
	const path = "/tasks/outputs/outputs/result.json"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"outputs"`) {
		t.Fatalf("download status %d, body %q", w.Code, w.Body.String())
	}
	for range 2 {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/tasks/outputs", nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("cleanup status = %d", w.Code)
		}
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("download after cleanup status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, taskRequest(t, spec, nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate after cleanup status = %d", w.Code)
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
	f, size := store.open("task", "result.json")
	if f == nil || size != 3 {
		t.Fatal("could not open download")
	}
	defer f.Close()
	<-time.After(time.Until(expires))
	if f, _ := store.open("task", "result.json"); f != nil {
		f.Close()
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
	if data, err := io.ReadAll(f); err != nil || string(data) != "123" {
		t.Fatalf("open download interrupted: %q, %v", data, err)
	}
}

func TestTaskOutputRetentionCapacity(t *testing.T) {
	d := testDaemon(t, Config{RetainedBytes: 128})
	h := d.Handler()
	submit := func(id, code string) decodedEvent {
		t.Helper()
		w := httptest.NewRecorder()
		inputs := map[string]string{"bin/0": strings.Repeat("x", 80)}
		h.ServeHTTP(w, taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, inputs))
		dec := json.NewDecoder(w.Body)
		var ack decodedEvent
		if err := dec.Decode(&ack); err != nil || ack.Type != "accepted" {
			t.Fatalf("accepted = %+v, %v", ack, err)
		}
		return finishTask(t, dec, code)
	}
	download := func(id string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tasks/"+id+"/outputs/result.json", nil))
		return w.Code
	}

	submit("first", "")
	if event := submit("full", "output_limit"); !hasResult(event) {
		t.Fatalf("output_limit event has no inline result: %+v", event)
	}
	if code := download("first"); code != http.StatusOK {
		t.Fatalf("unexpired output download status = %d", code)
	}

	// Simulate an elapsed expiry time whose timer callback has not run yet.
	d.outputs.mu.Lock()
	first := d.outputs.outputsByTaskID["first"]
	first.timer.Stop()
	first.expiresAt = time.Now().Add(-time.Second)
	d.outputs.mu.Unlock()

	submit("after_expiry", "")
	if _, err := os.Stat(first.dir); !os.IsNotExist(err) {
		t.Fatalf("expired directory still present: stat error = %v", err)
	}
	if code := download("after_expiry"); code != http.StatusOK {
		t.Fatalf("new output download status = %d", code)
	}

	d.outputs.close()
	if event := submit("shutdown", "crashed"); event.Message != "daemon shut down before retaining outputs" || !hasResult(event) {
		t.Fatalf("shutdown event = %+v", event)
	}
}

func TestTaskWithoutOutputsSkipsRetention(t *testing.T) {
	d := testDaemon(t, Config{})
	d.outputs.close() // A store that keeps nothing must not fail the task.
	w := httptest.NewRecorder()
	d.Handler().ServeHTTP(w, taskRequest(t, `{"taskId":"no-outputs","timeoutMs":60000}`, nil))
	dec := json.NewDecoder(w.Body)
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

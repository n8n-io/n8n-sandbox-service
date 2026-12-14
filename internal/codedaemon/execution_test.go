package codedaemon

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHungTaskTimesOut(t *testing.T) {
	daemon := testDaemon(t, Config{})
	recorder := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(recorder, taskRequest(t, `{"taskId":"hang","timeoutMs":50}`, nil))
	dec := json.NewDecoder(recorder.Body)
	var accepted, terminal decodedEvent
	if err := dec.Decode(&accepted); err != nil || accepted.Type != "accepted" {
		t.Fatalf("accepted = %+v, %v", accepted, err)
	}
	if err := decodeSkippingHeartbeats(dec, &terminal); err != nil || terminal.Type != "error" || terminal.Code != "timeout" {
		t.Fatalf("terminal = %+v, %v", terminal, err)
	}
}

type blockedFlush struct {
	http.ResponseWriter
	resume <-chan struct{}
}

func (w blockedFlush) Flush() {
	<-w.resume
}

func TestTimeoutKillsRuntimeGroupWhileAcceptedFlushIsBlocked(t *testing.T) {
	testRuntimeGroupCleanup(t, false)
}

func TestRuntimeExitKillsChildHoldingControlSocket(t *testing.T) {
	testRuntimeGroupCleanup(t, true)
}

func testRuntimeGroupCleanup(t *testing.T, killLeader bool) {
	t.Helper()
	daemon := testDaemon(t, Config{})
	worker, err := daemon.supervisor.getWorker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	spec := `{"taskId":"hang-with-child","timeoutMs":2000}`
	if killLeader {
		spec = `{"taskId":"hang-with-child","timeoutMs":60000}`
	}
	request := taskRequest(t, spec, map[string]string{"bin/0": listener.Addr().String()})
	recorder := httptest.NewRecorder()
	resume := make(chan struct{})
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		daemon.Handler().ServeHTTP(blockedFlush{recorder, resume}, request)
	}()
	defer func() {
		close(resume)
		<-handled
	}()

	child, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if killLeader {
		if err := worker.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-worker.done:
	case <-time.After(cancelGrace + 4*time.Second):
		t.Fatal("runtime did not exit while the response flush was blocked")
	}
	if err := child.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected the runtime child to exit too, got %v", err)
	}
}

// The cancel arrives after the runtime reported the result, but before the
// watcher has read it.
func TestCancelAfterTaskFinishedKeepsRuntime(t *testing.T) {
	daemon := testDaemon(t, Config{})
	taskExecution, err := daemon.supervisor.dispatch(t.Context(), "no-outputs", daemon.cfg.WorkDir, time.Minute, daemon.markDispatched)
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !isFinished(taskExecution); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the runtime did not report the result")
		}
	}
	if daemon.supervisor.requestCancel("no-outputs") {
		t.Fatal("cancel of a finished task was accepted")
	}
	if outcome := taskExecution.watch(t.Context()); outcome.code != "" {
		t.Fatalf("outcome = %+v", outcome)
	}
	taskExecution.close()
	if !daemon.supervisor.isHealthy() || taskExecution.worker.isStopped() {
		t.Fatal("late cancel stopped the runtime")
	}
}

func isFinished(taskExecution *execution) bool {
	taskExecution.worker.mu.Lock()
	defer taskExecution.worker.mu.Unlock()
	return taskExecution.finished
}

func TestTaskThatFinishesDuringCancelReportsResult(t *testing.T) {
	daemon := testDaemon(t, Config{})
	taskExecution, err := daemon.supervisor.dispatch(t.Context(), "finish-on-cancel", daemon.cfg.WorkDir, time.Minute, daemon.markDispatched)
	if err != nil {
		t.Fatal(err)
	}
	if !daemon.supervisor.requestCancel("finish-on-cancel") {
		t.Fatal("cancel was not accepted")
	}
	outcome := taskExecution.watch(t.Context())
	if outcome.code != "" || outcome.result.Type != "done" {
		t.Fatalf("outcome = %+v, want the task's result", outcome)
	}
	taskExecution.close()
}

// The runtime sent the task's result and then the cancel reply. Both are
// buffered before sendCancel reads either of them.
func TestSendCancelPrefersResultOverCancelReply(t *testing.T) {
	conn, runtimeEnd := net.Pipe()
	t.Cleanup(func() { _ = conn.Close(); _ = runtimeEnd.Close() })
	go func() { _, _ = io.Copy(io.Discard, runtimeEnd) }()
	runtimeWorker := newWorker(nil, conn)
	for range 20 {
		taskExecution := newExecution(runtimeWorker, "task", time.Now())
		taskExecution.result <- workerMessage{Type: messageTypeDone, TaskID: "task"}
		taskExecution.cancelAck <- struct{}{}
		if msg, ok := taskExecution.sendCancel(); !ok || msg.Type != messageTypeDone {
			t.Fatalf("sendCancel = %+v, %v; want the task's result", msg, ok)
		}
	}
}

// The runtime sent the task's result and then exited before it replied to
// the cancel.
func TestSendCancelKeepsResultAfterRuntimeExit(t *testing.T) {
	conn, runtimeEnd := net.Pipe()
	t.Cleanup(func() { _ = conn.Close(); _ = runtimeEnd.Close() })
	go func() { _, _ = io.Copy(io.Discard, runtimeEnd) }()
	runtimeWorker := newWorker(nil, conn)
	runtimeWorker.stopOnce.Do(func() {}) // the runtime already exited, so kill has nothing to do
	close(runtimeWorker.done)
	for range 20 {
		taskExecution := newExecution(runtimeWorker, "task", time.Now())
		taskExecution.result <- workerMessage{Type: messageTypeDone, TaskID: "task"}
		if msg, ok := taskExecution.sendCancel(); !ok || msg.Type != messageTypeDone {
			t.Fatalf("sendCancel = %+v, %v; want the task's result", msg, ok)
		}
	}
}

func TestUnsolicitedCancelReplyIsIgnored(t *testing.T) {
	taskExecution := newExecution(nil, "task", time.Now())
	taskExecution.acknowledgeCancel()
	if len(taskExecution.cancelAck) != 0 {
		t.Fatal("kept a cancel reply before the cancel was sent")
	}
	taskExecution.cancelSent = true
	taskExecution.acknowledgeCancel()
	if len(taskExecution.cancelAck) != 1 {
		t.Fatal("dropped the reply to a sent cancel")
	}
}

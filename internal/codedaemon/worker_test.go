package codedaemon

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testDaemon(t *testing.T, cfg Config) *Daemon {
	t.Helper()
	if cfg.WorkDir == "" {
		cfg.WorkDir = t.TempDir()
	}
	if cfg.RuntimeCommand == nil {
		cfg.RuntimeCommand = []string{os.Args[0], "-test.run=^TestRuntimeFixture$", "--", "runtime-fixture"}
	}
	cfg.AllowLocalClients = true
	daemon := New(cfg)
	t.Cleanup(daemon.Close)
	return daemon
}

func TestRuntimeFixture(t *testing.T) {
	if os.Args[len(os.Args)-1] == "runtime-child" {
		conn, err := net.Dial("tcp4", os.Args[len(os.Args)-2])
		if err != nil {
			os.Exit(2)
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	if os.Args[len(os.Args)-1] != "runtime-fixture" {
		return
	}
	file := os.NewFile(3, "control")
	defer file.Close()
	enc, dec := json.NewEncoder(file), json.NewDecoder(file)
	if enc.Encode(workerMessage{Type: "ready"}) != nil {
		return
	}
	for {
		var message workerMessage
		if dec.Decode(&message) != nil {
			return
		}
		if message.Type == "cancel" {
			reply := "cancelled"
			if message.TaskID == "finish-on-cancel" {
				reply = "done"
			}
			if enc.Encode(workerMessage{Type: reply, TaskID: message.TaskID}) != nil {
				return
			}
			continue
		}
		if message.Type != "start" {
			os.Exit(2)
		}
		if message.TaskID == "largest" || message.TaskID == "oversized" {
			// Pad the error so the message, with its newline, is exactly
			// maxControlMessage bytes, or one byte more.
			msg := workerMessage{Type: "error", TaskID: message.TaskID, Error: json.RawMessage(`""`)}
			encoded, _ := json.Marshal(msg)
			pad := maxControlMessage - len(encoded) - 1
			if message.TaskID == "oversized" {
				pad++
			}
			msg.Error = json.RawMessage(`"` + strings.Repeat("x", pad) + `"`)
			if enc.Encode(msg) != nil {
				os.Exit(2)
			}
			continue
		}
		if message.TaskID == "user-error" {
			// A runtime keeps console output in result.json, also on a user error.
			if os.WriteFile(filepath.Join(message.Dir, "out", "result.json"), []byte(`{"console":["before throw"]}`), 0o600) != nil ||
				enc.Encode(workerMessage{Type: "error", TaskID: message.TaskID, Error: json.RawMessage(`{"message":"boom","timeoutMs":60000}`)}) != nil {
				os.Exit(2)
			}
			continue
		}
		if message.TaskID == "no-outputs" {
			if enc.Encode(workerMessage{Type: "done", TaskID: message.TaskID}) != nil {
				os.Exit(2)
			}
			continue
		}
		if message.TaskID == "quiet" {
			time.Sleep(heartbeatInterval + 250*time.Millisecond)
		}
		if message.TaskID == "hang" {
			time.Sleep(time.Minute)
		}
		if message.TaskID == "outputs-on-release" {
			// The test creates this file in the working directory of the runtime.
			for _, err := os.Stat("release"); err != nil; _, err = os.Stat("release") {
				time.Sleep(time.Millisecond)
			}
		}
		if message.TaskID == "pending" || message.TaskID == "cooperative" || message.TaskID == "finish-on-cancel" {
			continue
		}
		_, _ = os.Stdout.WriteString("raw-runtime-stdout\n")
		_, _ = os.Stderr.WriteString("raw-runtime-stderr\n")
		input, err := os.ReadFile(filepath.Join(message.Dir, "in", "bin", "0"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			os.Exit(2)
		}
		if message.TaskID == "hang-with-child" {
			child := exec.Command(os.Args[0], "-test.run=^TestRuntimeFixture$", "--", string(input), "runtime-child")
			child.ExtraFiles = []*os.File{file}
			_ = child.Run()
			os.Exit(2)
		}
		result, _ := json.Marshal([]string{strconv.Itoa(os.Getpid()), message.TaskID, string(input)})
		if os.WriteFile(filepath.Join(message.Dir, "out", "result.json"), result, 0o600) != nil ||
			enc.Encode(workerMessage{Type: "done", TaskID: message.TaskID}) != nil {
			os.Exit(2)
		}
		if message.TaskID == "exit-after-result" {
			os.Exit(3)
		}
	}
}

func TestWorkerExitPreservesResult(t *testing.T) {
	daemon := testDaemon(t, Config{})
	req := taskRequest(t, `{"taskId":"exit-after-result","timeoutMs":60000}`, nil)
	task, mr := daemon.admit(httptest.NewRecorder(), req)
	if mr == nil {
		t.Fatal("request was not admitted")
	}
	defer task.end()
	spec := task.spec
	dir, err := daemon.stageInputs(mr)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.attachDir(dir); err != nil {
		t.Fatal(err)
	}
	taskExecution, err := daemon.dispatch(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	defer taskExecution.close()
	select {
	case <-taskExecution.worker.done:
	case <-time.After(3 * time.Second):
		t.Fatal("runtime did not exit")
	}
	// The buffered terminal result is still readable after process cleanup.
	outcome := taskExecution.watch(t.Context())
	done, isDone := daemon.resultEvent(spec, task.outRoot, outcome.result).(doneEvent)
	if outcome.code != "" || !isDone {
		t.Fatalf("terminal outcome = %+v", outcome)
	}
	var result []string
	if err := json.Unmarshal(done.Result, &result); err != nil || len(result) != 3 || result[1] != spec.TaskID {
		t.Fatalf("result = %s, %v", done.Result, err)
	}
}

func TestStageAndDispatchSharedRuntime(t *testing.T) {
	daemon := testDaemon(t, Config{MaxConcurrency: 2})
	ctx := t.Context()
	type pending struct {
		task          *admittedTask
		taskExecution *execution
		dir           string
	}
	var tasks []pending
	for _, id := range []string{"first", "second"} {
		request := taskRequest(t, `{"taskId":"`+id+`","timeoutMs":60000}`, map[string]string{"bin/0": id})
		admitted, mr := daemon.admit(httptest.NewRecorder(), request)
		if mr == nil {
			t.Fatal("request was not admitted")
		}
		defer admitted.end()
		dir, err := daemon.stageInputs(mr)
		if err != nil {
			t.Fatal(err)
		}
		if err := admitted.attachDir(dir); err != nil {
			t.Fatal(err)
		}
		taskExecution, err := daemon.dispatch(ctx, admitted)
		if err != nil {
			t.Fatal(err)
		}
		defer taskExecution.close()
		tasks = append(tasks, pending{admitted, taskExecution, dir})
	}
	if tasks[0].taskExecution.worker != tasks[1].taskExecution.worker {
		t.Fatal("tasks used different workers")
	}
	for _, task := range tasks {
		select {
		case msg := <-task.taskExecution.result:
			if msg.Type != "done" || msg.TaskID != task.taskExecution.id {
				t.Fatalf("unexpected result: %+v", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing runtime result")
		}
		content, err := os.ReadFile(filepath.Join(task.dir, "out", "result.json"))
		var result []string
		if err != nil || json.Unmarshal(content, &result) != nil || len(result) != 3 || result[1] != task.taskExecution.id || result[2] != task.taskExecution.id {
			t.Fatalf("wrong result: %q (%v)", content, err)
		}
		task.task.end()
		if _, err := os.Stat(task.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("task directory kept after end: %v", err)
		}
		if _, err := daemon.tasks.reserve(task.task.spec); !errors.Is(err, errDuplicateTask) {
			t.Fatalf("duplicate accepted after cleanup: %v", err)
		}
	}
}

func TestRuntimeLifecycleFixture(t *testing.T) {
	if len(os.Args) < 5 || os.Args[len(os.Args)-3] != "lifecycle-fixture" {
		return
	}
	mode, addr := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	if mode == "descendant" {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			os.Exit(2)
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	file := os.NewFile(3, "control")
	defer file.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestRuntimeLifecycleFixture$", "--", "lifecycle-fixture", "descendant", addr)
	child.ExtraFiles = []*os.File{file} // keep FD 3 open even if the leader crashes
	if child.Start() != nil || json.NewEncoder(file).Encode(workerMessage{Type: "ready"}) != nil {
		os.Exit(2)
	}
	dec := json.NewDecoder(file)
	for {
		var message workerMessage
		if dec.Decode(&message) != nil {
			return
		}
		if message.TaskID == "crash" {
			os.Exit(7)
		}
	}
}

func TestStoppedWorkerFailsPendingTasksAndCleansUpDescendants(t *testing.T) {
	for _, mode := range []string{"shutdown", "crash"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			const timeout = 5 * time.Second
			daemon := testDaemon(t, Config{RuntimeCommand: []string{
				os.Args[0], "-test.run=^TestRuntimeLifecycleFixture$", "--", "lifecycle-fixture", "leader", listener.Addr().String(),
			}})
			pending, err := dispatchTask(t.Context(), daemon, "pending", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0))
			if err != nil {
				t.Fatal(err)
			}
			defer pending.close()
			if err := listener.SetDeadline(time.Now().Add(timeout)); err != nil {
				t.Fatal(err)
			}
			descendant, err := listener.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer descendant.Close()

			if mode == "crash" {
				crash, err := dispatchTask(t.Context(), daemon, "crash", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0))
				if err != nil {
					t.Fatal(err)
				}
				defer crash.close()
			} else {
				go daemon.Close()
			}
			select {
			case _, ok := <-pending.result:
				if ok {
					t.Fatal("unexpected result from stopped worker")
				}
			case <-time.After(timeout):
				t.Fatal("pending task was not unblocked")
			}
			if _, err := dispatchTask(t.Context(), daemon, "next", daemon.cfg.WorkDir, daemon.cfg.taskTimeout(0)); !errors.Is(err, errWorkerUnavailable) {
				t.Fatalf("unexpected dispatch error: %v", err)
			}
			probe := httptest.NewRecorder()
			daemon.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if probe.Code != http.StatusServiceUnavailable {
				t.Fatalf("worker stopped but health probe returned %d", probe.Code)
			}
			if err := descendant.SetReadDeadline(time.Now().Add(timeout)); err != nil {
				t.Fatal(err)
			}
			if _, err := descendant.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("descendant connection remained open: %v", err)
			}
		})
	}
}

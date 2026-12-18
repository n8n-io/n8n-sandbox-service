package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

func shrinkCodeDrainRetryPause(t *testing.T, pause time.Duration) {
	t.Helper()
	prev := codeDrainRetryPause
	codeDrainRetryPause = pause
	t.Cleanup(func() { codeDrainRetryPause = prev })
}

// newTestCodeDrainer returns a drainer on a new store, and the function that
// ends its jobs. Make the stand-in runners first, so that the jobs end before
// the runners close.
func newTestCodeDrainer(t *testing.T) (*CodeDrainer, store.SandboxStore, context.CancelFunc) {
	t.Helper()
	sandboxStore := newSweepStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewCodeDrainer(ctx, sandboxStore, registry.New(45*time.Second), idleSweepConfig(), metrics.NewAPIRecorder(true)), sandboxStore, cancel
}

// seedDrainingSandbox saves a code sandbox that drains until drainDeadline,
// and returns its record.
func seedDrainingSandbox(t *testing.T, sandboxStore store.SandboxStore, controlAddr string, drainDeadline time.Time) *store.SandboxRecord {
	t.Helper()
	return seedDrainingSandboxWithID(t, sandboxStore, uuid.New().String(), controlAddr, drainDeadline)
}

// seedDrainingSandboxWithID is seedDrainingSandbox for a sandbox with the id.
// The SQLite store shares each sandbox lock between ids. staleID(0) to
// staleID(4) have a lock each, so their deletes do not wait for each other.
func seedDrainingSandboxWithID(t *testing.T, sandboxStore store.SandboxStore, id, controlAddr string, drainDeadline time.Time) *store.SandboxRecord {
	t.Helper()
	now := time.Now().Unix()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID:                    id,
		Status:                "running",
		CreatedAt:             now,
		LastActiveAt:          now,
		RunnerHTTPBase:        "https://127.0.0.1:9",
		RunnerControlGRPCAddr: controlAddr,
		TenantID:              store.AdminTenantID,
		Ephemeral:             true,
		Kind:                  sandboxkind.Code,
		Name:                  "name-" + id,
		OptionsHash:           "h",
		DrainingSince:         now,
		DrainDeadline:         drainDeadline.Unix(),
	}); err != nil {
		t.Fatalf("seed draining sandbox: %v", err)
	}
	return mustGet(t, sandboxStore, id)
}

// inAMinute is the drain deadline of a sandbox whose job has the time to end.
func inAMinute() time.Time {
	return time.Now().Add(time.Minute)
}

// startJob runs the job of rec. It returns a channel that is closed when the
// job ends.
func startJob(drainer *CodeDrainer, rec *store.SandboxRecord) <-chan struct{} {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		drainer.drainThenDelete(rec)
	}()
	return ended
}

func waitClosed(t *testing.T, what string, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// seenDrain is one delete RPC with a grace period that a drainRunner got.
type seenDrain struct {
	at          time.Time
	sandboxID   string
	gracePeriod time.Duration
	apiKey      string
}

// drainAnswer answers one delete RPC with a grace period. It returns whether
// the runner stopped no task, or the error of the RPC. ctx is the context of
// the RPC on the runner.
type drainAnswer func(ctx context.Context, gracePeriod time.Duration) (drained bool, err error)

// drainRunner is a stand-in runner. It records the delete RPCs with a grace
// period that it gets. It answers them in order with answers, and each later
// one with rest. Its fake gets the delete RPCs with no grace period.
type drainRunner struct {
	fake        *fakeSandboxControl
	controlAddr string
	mu          sync.Mutex
	answers     []drainAnswer
	rest        drainAnswer
	seen        []seenDrain
}

func newDrainRunner(t *testing.T, rest drainAnswer, answers ...drainAnswer) *drainRunner {
	t.Helper()
	runner := &drainRunner{answers: answers, rest: rest}
	runner.fake = &fakeSandboxControl{drainHook: runner.serve}
	runner.controlAddr = startFakeRunnerControl(t, runner.fake)
	return runner
}

func (r *drainRunner) serve(ctx context.Context, req *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error) {
	apiKey := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-api-key")) > 0 {
		apiKey = md.Get("x-api-key")[0]
	}
	gracePeriod := time.Duration(req.GetGracePeriodSeconds()) * time.Second
	r.mu.Lock()
	r.seen = append(r.seen, seenDrain{at: time.Now(), sandboxID: req.GetSandboxId(), gracePeriod: gracePeriod, apiKey: apiKey})
	answer := r.rest
	if len(r.answers) > 0 {
		answer, r.answers = r.answers[0], r.answers[1:]
	}
	r.mu.Unlock()
	drained, err := answer(ctx, gracePeriod)
	if err != nil {
		return nil, err
	}
	return &pb.DeleteSandboxResponse{Drained: drained}, nil
}

func (r *drainRunner) drains() []seenDrain {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen)
}

// deletes returns the sandbox ids of the delete RPCs with no grace period
// that the runner did.
func (r *drainRunner) deletes() []string {
	_, deleted := r.fake.calls()
	return deleted
}

// answerRemoved answers like a runner that removed the sandbox. drained tells
// whether it stopped no task.
func answerRemoved(drained bool) drainAnswer {
	return func(context.Context, time.Duration) (bool, error) { return drained, nil }
}

// answerCode answers like a runner that removed nothing.
func answerCode(code codes.Code) drainAnswer {
	return func(context.Context, time.Duration) (bool, error) {
		return false, status.Error(code, "the runner removed nothing")
	}
}

// holdDrain answers like the runner of a sandbox that does not drain. It
// waits until the caller goes away, then closes left.
func holdDrain(left chan<- struct{}) drainAnswer {
	return func(ctx context.Context, _ time.Duration) (bool, error) {
		<-ctx.Done()
		close(left)
		return false, status.FromContextError(ctx.Err()).Err()
	}
}

// lockedBuffer is a buffer that the loggers of several goroutines can write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureDebugLogs sends the default logger, debug lines too, to a buffer for
// the time of the test. It returns the text of the log and its events.
func captureDebugLogs(t *testing.T) func() (string, []map[string]any) {
	t.Helper()
	var buf lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return func() (string, []map[string]any) {
		text := buf.String()
		var events []map[string]any
		for line := range strings.Lines(text) {
			var event map[string]any
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatalf("log line is not JSON: %v", err)
			}
			events = append(events, event)
		}
		return text, events
	}
}

// eventsOf returns the events that have the message.
func eventsOf(events []map[string]any, message string) []map[string]any {
	var found []map[string]any
	for _, event := range events {
		if event["msg"] == message {
			found = append(found, event)
		}
	}
	return found
}

// When the runner has removed a sandbox, the job deletes it on its runner
// again, under the lock, and in the store. The first call is a delete with
// the time left as the grace period and the runner key, and the job sends it
// one time. The log tells whether the tasks ended in time.
func TestCodeDrainerDeletesASandboxThatItsRunnerRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		drained    bool
		wantReason string
	}{
		"the tasks have ended":   {drained: true, wantReason: "drained"},
		"the grace period ended": {drained: false, wantReason: "drain_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			runner := newDrainRunner(t, answerCode(codes.Unavailable), answerRemoved(tc.drained))
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

			drainer.Drain([]*store.SandboxRecord{rec})

			waitFor(t, "the record to go", func() bool { return mustGet(t, sandboxStore, rec.ID) == nil })
			if deleted := runner.deletes(); !slices.Equal(deleted, []string{rec.ID}) {
				t.Fatalf("runner deletes with no grace period = %v, want [%s]", deleted, rec.ID)
			}
			drains := runner.drains()
			if len(drains) != 1 {
				t.Fatalf("runner deletes with a grace period = %+v, want one", drains)
			}
			if drains[0].sandboxID != rec.ID || drains[0].apiKey != "runner-key" {
				t.Fatalf("runner delete with a grace period = %+v, want the sandbox id and the runner key", drains[0])
			}
			// The deadline is in whole seconds, so 59 to 60 seconds are left.
			if got := drains[0].gracePeriod; got != 59*time.Second && got != time.Minute {
				t.Fatalf("grace period = %s, want the time left until the drain deadline, rounded up", got)
			}
			waitFor(t, "the line of the delete", func() bool {
				_, events := logs()
				return len(eventsOf(events, "sandbox deleted")) == 1
			})
			_, events := logs()
			if line := eventsOf(events, "sandbox deleted")[0]; line["reason"] != tc.wantReason || line["sandbox_id"] != rec.ID {
				t.Fatalf("line of the delete = %v, want reason %s and the sandbox id", line, tc.wantReason)
			}
		})
	}
}

// After a runner call that fails, the job deletes nothing. It waits for the
// pause and calls the runner again.
func TestCodeDrainJobCallsTheRunnerAgainAfterThePause(t *testing.T) {
	const pause = 100 * time.Millisecond
	for _, failure := range []codes.Code{codes.Unavailable, codes.Internal, codes.ResourceExhausted, codes.DeadlineExceeded} {
		t.Run(failure.String(), func(t *testing.T) {
			shrinkCodeDrainRetryPause(t, pause)
			deletedAtSecondCall := make(chan []string, 1)
			var runner *drainRunner
			runner = newDrainRunner(t, answerCode(codes.Unavailable), answerCode(failure), func(context.Context, time.Duration) (bool, error) {
				deletedAtSecondCall <- runner.deletes()
				return true, nil
			})
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

			waitClosed(t, "the job to end", startJob(drainer, rec))

			drains := runner.drains()
			if len(drains) != 2 {
				t.Fatalf("runner deletes with a grace period = %+v, want two", drains)
			}
			if deleted := <-deletedAtSecondCall; len(deleted) != 0 {
				t.Fatalf("runner deletes with no grace period before the second call = %v, want none", deleted)
			}
			if gap := drains[1].at.Sub(drains[0].at); gap < pause {
				t.Fatalf("second call came %s after the first, want %s or more", gap, pause)
			}
			if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
				t.Fatalf("record still present after the second call: %+v", rec)
			}
		})
	}
}

// A runner call that fails makes one debug line with the sandbox id and the
// gRPC code. The line holds no error text, so no address of the runner.
func TestCodeDrainerLogsOnlyTheCodeOfAFailedRunnerCall(t *testing.T) {
	const unreachable = "127.0.0.1:1"
	for name, tc := range map[string]struct {
		controlAddr func(t *testing.T) string
		wantCode    codes.Code
	}{
		"the runner removed nothing": {
			controlAddr: func(t *testing.T) string { return newDrainRunner(t, answerCode(codes.Internal)).controlAddr },
			wantCode:    codes.Internal,
		},
		"no runner at the address": {
			controlAddr: func(*testing.T) string { return unreachable },
			wantCode:    codes.Unavailable,
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			controlAddr := tc.controlAddr(t)
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, controlAddr, inAMinute())

			if _, ok := drainer.removeAfterGracePeriod(rec, time.Minute); ok {
				t.Fatal("the call counts as done, want a failed call")
			}

			text, events := logs()
			lines := eventsOf(events, "code sandbox drain failed")
			if len(lines) != 1 {
				t.Fatalf("lines of the failed call = %v, want one", lines)
			}
			wantKeys := []string{"code", "level", "msg", "sandbox_id", "time"}
			if keys := slices.Sorted(maps.Keys(lines[0])); !slices.Equal(keys, wantKeys) {
				t.Fatalf("fields of the line = %v, want %v", keys, wantKeys)
			}
			if lines[0]["level"] != "DEBUG" || lines[0]["sandbox_id"] != rec.ID || lines[0]["code"] != tc.wantCode.String() {
				t.Fatalf("line = %v, want a debug line with the sandbox id and the code %s", lines[0], tc.wantCode)
			}
			if strings.Contains(text, controlAddr) {
				t.Fatalf("the log holds the runner address %s: %s", controlAddr, text)
			}
		})
	}
}

// Without the runner TLS files, no call goes to the runner, so none goes out
// without the client certificate.
func TestCodeDrainerCallsNoRunnerWithoutItsRunnerTLSFiles(t *testing.T) {
	runner := newDrainRunner(t, answerRemoved(true))
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.RunnerControlGRPCClientCAFile, cfg.RunnerControlGRPCClientCertFile, cfg.RunnerControlGRPCClientKeyFile = "", "", ""
	drainer := NewCodeDrainer(t.Context(), sandboxStore, registry.New(45*time.Second), cfg, nil)
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

	if _, ok := drainer.removeAfterGracePeriod(rec, time.Minute); ok {
		t.Fatal("the call counts as done, want a failed call")
	}
	if drains := runner.drains(); len(drains) != 0 {
		t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
	}
}

// When the delete of a sandbox that the runner removed fails, the job keeps
// the record and logs the failure. It tries the delete again, without a new
// wait for the tasks.
func TestCodeDrainJobTriesAFailedDeleteAgain(t *testing.T) {
	shrinkCodeDrainRetryPause(t, 10*time.Millisecond)
	logs := captureDebugLogs(t)
	var deleteTries atomic.Int32
	runner := newDrainRunner(t, answerRemoved(true))
	runner.fake.deleteHook = func(context.Context) { deleteTries.Add(1) }
	runner.fake.failDeletes(status.Error(codes.Internal, "delete failed"))
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

	ended := startJob(drainer, rec)

	waitFor(t, "a second delete after the failed one", func() bool { return deleteTries.Load() >= 2 })
	if mustGet(t, sandboxStore, rec.ID) == nil {
		t.Fatal("record deleted, want it kept while the runner delete fails")
	}
	_, events := logs()
	if lines := eventsOf(events, "delete drained code sandbox failed"); len(lines) == 0 || lines[0]["sandbox_id"] != rec.ID {
		t.Fatalf("lines of the failed delete = %v, want one or more with the sandbox id", lines)
	}

	runner.fake.failDeletes(nil)
	waitClosed(t, "the job to end", ended)
	if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
		t.Fatalf("record still present after the delete went through: %+v", rec)
	}
	if drains := runner.drains(); len(drains) != 1 {
		t.Fatalf("runner deletes with a grace period = %+v, want one", drains)
	}
}

// The delete runs on the record that the job reads again under the lock. A
// record that is no more draining there stays, and the job ends.
func TestCodeDrainJobKeepsARecordThatIsNoMoreDraining(t *testing.T) {
	runner := newDrainRunner(t, answerRemoved(true))
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	notDraining := mustGet(t, sandboxStore, seedCodeSandbox(t, sandboxStore, store.AdminTenantID, "name", runner.controlAddr, 0))
	outOfDate := *notDraining
	outOfDate.DrainingSince, outOfDate.DrainDeadline = time.Now().Unix(), inAMinute().Unix()

	waitClosed(t, "the job to end", startJob(drainer, &outOfDate))

	if deleted := runner.deletes(); len(deleted) != 0 {
		t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
	}
	if mustGet(t, sandboxStore, notDraining.ID) == nil {
		t.Fatal("record deleted, want it kept")
	}
	if drains := runner.drains(); len(drains) != 1 {
		t.Fatalf("runner deletes with a grace period = %+v, want one", drains)
	}
}

// drainDeadlineAfter returns the drain deadline that the API gives a sandbox
// for the grace period: a whole second, and never before the grace period
// ends.
func drainDeadlineAfter(gracePeriod time.Duration) time.Time {
	return time.Now().Add(gracePeriod).Truncate(time.Second).Add(time.Second)
}

// The drain deadline does not end a runner call in progress: the runner
// removes the sandbox at the deadline, and its answer comes after. The job
// then deletes the sandbox. The grace period is 1 second, the shortest one.
func TestCodeDrainJobDoesNotEndARunnerCallAtTheDrainDeadline(t *testing.T) {
	logs := captureDebugLogs(t)
	var callerLeft atomic.Bool
	runner := newDrainRunner(t, func(ctx context.Context, gracePeriod time.Duration) (bool, error) {
		select {
		case <-time.After(gracePeriod):
			return false, nil
		case <-ctx.Done():
			callerLeft.Store(true)
			return false, status.FromContextError(ctx.Err()).Err()
		}
	})
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	deadline := drainDeadlineAfter(time.Second)
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, deadline)

	waitClosed(t, "the job to end", startJob(drainer, rec))

	if callerLeft.Load() {
		t.Fatal("the job ended its runner call, want the call to go on after the drain deadline")
	}
	if time.Now().Before(deadline) {
		t.Fatal("the job ended before the drain deadline")
	}
	drains := runner.drains()
	if len(drains) != 1 || drains[0].gracePeriod < time.Second || drains[0].gracePeriod > 2*time.Second {
		t.Fatalf("runner deletes with a grace period = %+v, want one with the time left, 1 to 2 seconds", drains)
	}
	if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
		t.Fatalf("record still present after the runner removed the sandbox: %+v", rec)
	}
	_, events := logs()
	if lines := eventsOf(events, "sandbox deleted"); len(lines) != 1 || lines[0]["reason"] != "drain_timeout" {
		t.Fatalf("lines of the delete = %v, want one with the reason drain_timeout", lines)
	}
}

// A job starts no try after the drain deadline of its record. It leaves the
// record to the drain timeout sweep.
func TestCodeDrainJobStartsNoTryAfterTheDrainDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		runnerCall    drainAnswer
		deleteFailure error
	}{
		"the runner calls fail": {runnerCall: answerCode(codes.Unavailable)},
		"the deletes fail":      {runnerCall: answerRemoved(true), deleteFailure: status.Error(codes.Internal, "delete failed")},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkCodeDrainRetryPause(t, 50*time.Millisecond)
			var deleteTries atomic.Int32
			runner := newDrainRunner(t, tc.runnerCall)
			runner.fake.deleteHook = func(context.Context) { deleteTries.Add(1) }
			runner.fake.failDeletes(tc.deleteFailure)
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			deadline := drainDeadlineAfter(time.Second)
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, deadline)

			waitClosed(t, "the job to end", startJob(drainer, rec))

			if time.Now().Before(deadline) {
				t.Fatal("the job ended before the drain deadline")
			}
			tries := len(runner.drains()) + int(deleteTries.Load())
			if tries < 3 {
				t.Fatalf("tries before the drain deadline = %d, want one for each pause", tries)
			}
			time.Sleep(4 * codeDrainRetryPause)
			if got := len(runner.drains()) + int(deleteTries.Load()); got != tries {
				t.Fatalf("tries after the job ended = %d, want none", got-tries)
			}
			if mustGet(t, sandboxStore, rec.ID) == nil {
				t.Fatal("record deleted, want it left to the drain timeout sweep")
			}
		})
	}
}

// The delete of a sandbox that the runner removed has a time limit, which
// starts before the wait for a delete slot. At the limit, the record stays.
func TestCodeDrainerGivesUpADeleteAtItsTimeLimit(t *testing.T) {
	const budget = 200 * time.Millisecond
	for name, block := range map[string]func(t *testing.T, drainer *CodeDrainer, sandboxStore store.SandboxStore, id string){
		"the delete slots are all taken": func(t *testing.T, drainer *CodeDrainer, _ store.SandboxStore, _ string) {
			if err := drainer.deleteSlots.Acquire(context.Background(), config.CodeDrainDeleteConcurrency); err != nil {
				t.Fatalf("take the delete slots: %v", err)
			}
		},
		"the sandbox lock is held": func(t *testing.T, _ *CodeDrainer, sandboxStore store.SandboxStore, id string) {
			unlock, err := sandboxStore.LockSandbox(context.Background(), id)
			if err != nil {
				t.Fatalf("lock sandbox: %v", err)
			}
			t.Cleanup(unlock)
		},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkRunnerLifecycleBudget(t, budget)
			runner := newDrainRunner(t, answerRemoved(true))
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())
			block(t, drainer, sandboxStore, rec.ID)

			start := time.Now()
			if drainer.deleteRemoved(rec, true) {
				t.Fatal("the delete counts as done, want a delete that did not start")
			}

			if waited := time.Since(start); waited < budget || waited > 20*budget {
				t.Fatalf("the delete gave up after %s, want its time limit of %s", waited, budget)
			}
			if deleted := runner.deletes(); len(deleted) != 0 {
				t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
			}
			if mustGet(t, sandboxStore, rec.ID) == nil {
				t.Fatal("record deleted, want it kept")
			}
		})
	}
}

// Drain returns while the runner holds every call, and the runner calls have
// no bound. The deletes that run at the same time have one.
func TestCodeDrainerBoundsTheDeletesNotTheRunnerCalls(t *testing.T) {
	const sandboxes = config.CodeDrainDeleteConcurrency + 3

	var callsInProgress atomic.Int32
	releaseCalls := make(chan struct{})
	runner := newDrainRunner(t, func(ctx context.Context, _ time.Duration) (bool, error) {
		callsInProgress.Add(1)
		select {
		case <-releaseCalls:
		case <-ctx.Done():
		}
		return true, nil
	})
	var deletesInProgress, peak atomic.Int32
	releaseDeletes := make(chan struct{})
	runner.fake.deleteHook = func(ctx context.Context) {
		count := deletesInProgress.Add(1)
		defer deletesInProgress.Add(-1)
		for {
			currentPeak := peak.Load()
			if count <= currentPeak || peak.CompareAndSwap(currentPeak, count) {
				break
			}
		}
		select {
		case <-releaseDeletes:
		case <-ctx.Done():
		}
	}
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	var records []*store.SandboxRecord
	for index := range sandboxes {
		records = append(records, seedDrainingSandboxWithID(t, sandboxStore, staleID(index), runner.controlAddr, inAMinute()))
	}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		drainer.Drain(records)
	}()
	waitClosed(t, "Drain to return", returned)
	waitFor(t, "every runner call to be in progress", func() bool { return callsInProgress.Load() == sandboxes })
	close(releaseCalls)

	waitFor(t, "the deletes to reach their bound", func() bool {
		return deletesInProgress.Load() >= config.CodeDrainDeleteConcurrency
	})
	time.Sleep(100 * time.Millisecond) // room for one more delete to start if unbounded
	if got := peak.Load(); got != config.CodeDrainDeleteConcurrency {
		t.Fatalf("peak of deletes in progress = %d, want %d", got, config.CodeDrainDeleteConcurrency)
	}
	close(releaseDeletes)

	waitFor(t, "every record to go", func() bool {
		left, err := sandboxStore.List(store.KindFilter(sandboxkind.Code))
		return err == nil && len(left) == 0
	})
	if got := peak.Load(); got != config.CodeDrainDeleteConcurrency {
		t.Fatalf("peak of deletes in progress at the end = %d, want %d", got, config.CodeDrainDeleteConcurrency)
	}
}

// A delete with no grace period can come while a job waits for the tasks. It
// deletes the sandbox at once. The job then finds no sandbox on the runner
// and no record, and ends without a second delete.
func TestCodeDrainJobEndsAfterADeleteWithNoGracePeriod(t *testing.T) {
	shrinkCodeDrainRetryPause(t, 10*time.Millisecond)
	sandboxGone := make(chan struct{})
	runner := newDrainRunner(t, answerRemoved(true), func(ctx context.Context, _ time.Duration) (bool, error) {
		// The removal of the sandbox ends the connection to its daemon.
		select {
		case <-sandboxGone:
		case <-ctx.Done():
		}
		return false, status.Error(codes.Unavailable, "sandbox daemon unavailable")
	})
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

	ended := startJob(drainer, rec)
	waitFor(t, "the job to wait for the tasks", func() bool { return len(runner.drains()) == 1 })
	deleted, err := deleteCodeSandbox(context.Background(), sandboxStore, drainer.registry, drainer.config, rec.ID, func(*store.SandboxRecord) bool { return true })
	if err != nil || deleted == nil {
		t.Fatalf("delete with no grace period = %v, %v; want a delete", deleted, err)
	}
	close(sandboxGone)

	waitClosed(t, "the job to end", ended)
	if deleted := runner.deletes(); !slices.Equal(deleted, []string{rec.ID}) {
		t.Fatalf("runner deletes with no grace period = %v, want the one of the delete with no grace period", deleted)
	}
	if drains := runner.drains(); len(drains) != 2 {
		t.Fatalf("runner deletes with a grace period = %+v, want two", drains)
	}
}

// Two jobs of one sandbox both wait for its tasks. One of them deletes the
// sandbox, and the other one finds no record.
func TestTwoCodeDrainJobsOfOneSandboxDeleteItOnce(t *testing.T) {
	logs := captureDebugLogs(t)
	releaseCalls := make(chan struct{})
	runner := newDrainRunner(t, func(ctx context.Context, _ time.Duration) (bool, error) {
		select {
		case <-releaseCalls:
		case <-ctx.Done():
		}
		return true, nil
	})
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

	first, second := startJob(drainer, rec), startJob(drainer, rec)
	waitFor(t, "both jobs to wait for the tasks", func() bool { return len(runner.drains()) == 2 })
	close(releaseCalls)

	waitClosed(t, "the first job to end", first)
	waitClosed(t, "the second job to end", second)
	if deleted := runner.deletes(); !slices.Equal(deleted, []string{rec.ID}) {
		t.Fatalf("runner deletes with no grace period = %v, want one", deleted)
	}
	if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
		t.Fatalf("record still present: %+v", rec)
	}
	if _, events := logs(); len(eventsOf(events, "sandbox deleted")) != 1 {
		t.Fatalf("lines of the delete = %v, want one", eventsOf(events, "sandbox deleted"))
	}
}

// An API pod can stop after the runner removed the sandbox and before the job
// deleted the record. The record stays, and the drain timeout sweep deletes
// it at the drain deadline.
func TestCodeDrainSweepDeletesTheRecordThatAStoppedJobLeft(t *testing.T) {
	var stopPod context.CancelFunc
	runner := newDrainRunner(t, func(context.Context, time.Duration) (bool, error) {
		stopPod()
		return true, nil
	})
	drainer, sandboxStore, cancel := newTestCodeDrainer(t)
	stopPod = cancel
	deadline := inAMinute()
	rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, deadline)

	waitClosed(t, "the job to end", startJob(drainer, rec))

	if deleted := runner.deletes(); len(deleted) != 0 {
		t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
	}
	if mustGet(t, sandboxStore, rec.ID) == nil {
		t.Fatal("record deleted by a job whose pod stopped, want it kept")
	}

	sweepCodeDrainTimeouts(context.Background(), sandboxStore, drainer.registry, drainer.config, runnerControlTLS(drainer.config), nil, deadline)

	if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
		t.Fatalf("record still present after the sweep: %+v", rec)
	}
}

// When the context of the drainer ends, a job ends where it is. It starts no
// runner call and no delete after it sees the end.
func TestCodeDrainJobsEndWithTheContext(t *testing.T) {
	t.Run("while the runner holds the call", func(t *testing.T) {
		left := make(chan struct{})
		runner := newDrainRunner(t, holdDrain(left))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

		ended := startJob(drainer, rec)
		waitFor(t, "the call to reach the runner", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		waitClosed(t, "the runner to see the drainer go away", left)
		if deleted := runner.deletes(); len(deleted) != 0 {
			t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
		}
	})

	t.Run("while the job waits to call the runner again", func(t *testing.T) {
		runner := newDrainRunner(t, answerCode(codes.Unavailable))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

		ended := startJob(drainer, rec)
		waitFor(t, "the call to fail", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		if drains := runner.drains(); len(drains) != 1 {
			t.Fatalf("runner deletes with a grace period = %+v, want no call after the context ended", drains)
		}
	})

	t.Run("while the job waits for its turn to delete", func(t *testing.T) {
		releaseDeletes := make(chan struct{})
		var deletesInProgress atomic.Int32
		runner := newDrainRunner(t, answerRemoved(true))
		runner.fake.deleteHook = func(context.Context) {
			deletesInProgress.Add(1)
			<-releaseDeletes
		}
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		var deleting []*store.SandboxRecord
		for index := range config.CodeDrainDeleteConcurrency {
			deleting = append(deleting, seedDrainingSandboxWithID(t, sandboxStore, staleID(index), runner.controlAddr, inAMinute()))
		}
		waiting := seedDrainingSandboxWithID(t, sandboxStore, staleID(config.CodeDrainDeleteConcurrency), runner.controlAddr, inAMinute())

		drainer.Drain(deleting)
		waitFor(t, "the deletes to reach their bound", func() bool {
			return deletesInProgress.Load() == config.CodeDrainDeleteConcurrency
		})
		ended := startJob(drainer, waiting)
		waitFor(t, "the runner call of the last sandbox", func() bool {
			return len(runner.drains()) == config.CodeDrainDeleteConcurrency+1
		})
		cancel()

		waitClosed(t, "the job to end", ended)
		close(releaseDeletes)
		waitFor(t, "the deletes in progress to end", func() bool {
			return len(runner.deletes()) == config.CodeDrainDeleteConcurrency
		})
		if deleted := runner.deletes(); slices.Contains(deleted, waiting.ID) {
			t.Fatalf("runner deletes with no grace period = %v, want the sandbox that waited left out", deleted)
		}
		if mustGet(t, sandboxStore, waiting.ID) == nil {
			t.Fatal("record of the sandbox that waited deleted, want it kept")
		}
	})

	t.Run("while the job waits for the sandbox lock", func(t *testing.T) {
		logs := captureDebugLogs(t)
		runner := newDrainRunner(t, answerRemoved(true))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())
		unlock, err := sandboxStore.LockSandbox(context.Background(), rec.ID)
		if err != nil {
			t.Fatalf("lock sandbox: %v", err)
		}
		defer unlock()

		ended := startJob(drainer, rec)
		waitFor(t, "the call to reach the runner", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		if deleted := runner.deletes(); len(deleted) != 0 {
			t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
		}
		if _, events := logs(); len(eventsOf(events, "delete drained code sandbox failed")) != 0 {
			t.Fatalf("the job logged a failed delete, want no line for a delete that the context ended: %v", events)
		}
	})

	t.Run("before the job starts", func(t *testing.T) {
		runner := newDrainRunner(t, answerRemoved(true))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())
		cancel()

		waitClosed(t, "the job to end", startJob(drainer, rec))

		if drains := runner.drains(); len(drains) != 0 {
			t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
		}
		if deleted := runner.deletes(); len(deleted) != 0 {
			t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
		}
	})
}

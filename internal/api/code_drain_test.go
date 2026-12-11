package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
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
	drainer, err := NewCodeDrainer(ctx, sandboxStore, registry.New(45*time.Second), idleSweepConfig(), metrics.NewAPIRecorder(true))
	if err != nil {
		t.Fatalf("create drainer: %v", err)
	}
	return drainer, sandboxStore, cancel
}

// seedDrainingSandbox saves a code sandbox that drains since drainingSince, in
// Unix seconds, and returns its record.
func seedDrainingSandbox(t *testing.T, sandboxStore store.SandboxStore, runnerURL, controlAddr string, drainingSince int64) *store.SandboxRecord {
	t.Helper()
	return seedDrainingSandboxWithID(t, sandboxStore, uuid.New().String(), runnerURL, controlAddr, drainingSince)
}

// seedDrainingSandboxWithID is seedDrainingSandbox for a sandbox with the id.
// The SQLite store shares each sandbox lock between ids. staleID(0) to
// staleID(4) have a lock each, so their deletes do not wait for each other.
func seedDrainingSandboxWithID(t *testing.T, sandboxStore store.SandboxStore, id, runnerURL, controlAddr string, drainingSince int64) *store.SandboxRecord {
	t.Helper()
	now := time.Now().Unix()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID:                    id,
		Status:                "running",
		CreatedAt:             now,
		LastActiveAt:          now,
		RunnerHTTPBase:        runnerURL,
		RunnerControlGRPCAddr: controlAddr,
		TenantID:              store.AdminTenantID,
		Ephemeral:             true,
		Kind:                  store.KindCode,
		Name:                  "name-" + id,
		OptionsHash:           "h",
		DrainingSince:         drainingSince,
	}); err != nil {
		t.Fatalf("seed draining sandbox: %v", err)
	}
	return mustGet(t, sandboxStore, id)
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

// seenDrain is one request that a drainRunner got.
type seenDrain struct {
	at            time.Time
	method, path  string
	apiKey        string
	contentLength int64
	body          string
}

// drainRunner is a stand-in runner that records the requests it gets. It
// answers them in order with answers, and each later one with rest.
type drainRunner struct {
	*httptest.Server
	mu      sync.Mutex
	answers []http.HandlerFunc
	rest    http.HandlerFunc
	seen    []seenDrain
}

func newDrainRunner(t *testing.T, rest http.HandlerFunc, answers ...http.HandlerFunc) *drainRunner {
	t.Helper()
	runner := &drainRunner{answers: answers, rest: rest}
	runner.Server = newTestRunnerServer(t, http.HandlerFunc(runner.serve))
	return runner
}

func (r *drainRunner) serve(writer http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.seen = append(r.seen, seenDrain{
		at:            time.Now(),
		method:        req.Method,
		path:          req.URL.Path,
		apiKey:        req.Header.Get("X-Api-Key"),
		contentLength: req.ContentLength,
		body:          string(body),
	})
	answer := r.rest
	if len(r.answers) > 0 {
		answer, r.answers = r.answers[0], r.answers[1:]
	}
	r.mu.Unlock()
	answer(writer, req)
}

func (r *drainRunner) drains() []seenDrain {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen)
}

func answerStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// answerGone answers like a runner that no longer has the sandbox.
func answerGone(writer http.ResponseWriter, _ *http.Request) {
	sandboxproxy.MarkSandboxGone(writer.Header())
	writer.WriteHeader(http.StatusNotFound)
}

// answerNothing closes the connection without an answer.
func answerNothing(http.ResponseWriter, *http.Request) {
	panic(http.ErrAbortHandler)
}

// holdDrain answers like the runner of a daemon that does not drain. It waits
// until the caller goes away, then closes left.
func holdDrain(left chan<- struct{}) http.HandlerFunc {
	return func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
		close(left)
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

// A sandbox whose daemon has drained, or that its runner no longer has, is
// deleted on its runner and in the store. The drain is a POST with the runner
// key and no body, and the job sends it one time.
func TestCodeDrainerDeletesASandboxThatDrained(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"the daemon has drained":               answerStatus(http.StatusNoContent),
		"the runner no longer has the sandbox": answerGone,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			fake := &fakeSandboxControl{}
			runner := newDrainRunner(t, answerStatus(http.StatusServiceUnavailable), answer)
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

			drainer.Drain([]*store.SandboxRecord{rec})

			waitFor(t, "the record to go", func() bool { return mustGet(t, sandboxStore, rec.ID) == nil })
			if _, deleted := fake.calls(); !slices.Equal(deleted, []string{rec.ID}) {
				t.Fatalf("runner deletes = %v, want [%s]", deleted, rec.ID)
			}
			want := seenDrain{method: http.MethodPost, path: "/sandboxes/" + rec.ID + "/drain", apiKey: "runner-key"}
			drains := runner.drains()
			if len(drains) != 1 {
				t.Fatalf("drains = %+v, want one", drains)
			}
			drains[0].at = time.Time{}
			if drains[0] != want {
				t.Fatalf("drain = %+v, want %+v", drains[0], want)
			}
			waitFor(t, "the line of the delete", func() bool {
				_, events := logs()
				return len(eventsOf(events, "sandbox deleted")) == 1
			})
			_, events := logs()
			if line := eventsOf(events, "sandbox deleted")[0]; line["reason"] != "drained" || line["sandbox_id"] != rec.ID {
				t.Fatalf("line of the delete = %v, want reason drained and the sandbox id", line)
			}
		})
	}
}

// After an answer that is not a drained daemon or a gone sandbox, and after no
// answer, the job deletes nothing. It waits for the pause and sends the drain
// again.
func TestCodeDrainJobSendsAFailedDrainAgainAfterThePause(t *testing.T) {
	const pause = 100 * time.Millisecond
	for name, failure := range map[string]http.HandlerFunc{
		"404 without the gone header": answerStatus(http.StatusNotFound),
		"429":                         answerStatus(http.StatusTooManyRequests),
		"500":                         answerStatus(http.StatusInternalServerError),
		"503":                         answerStatus(http.StatusServiceUnavailable),
		"no answer":                   answerNothing,
	} {
		t.Run(name, func(t *testing.T) {
			shrinkCodeDrainRetryPause(t, pause)
			fake := &fakeSandboxControl{}
			deletedAtSecondDrain := make(chan []string, 1)
			runner := newDrainRunner(t, answerStatus(http.StatusServiceUnavailable), failure, func(writer http.ResponseWriter, _ *http.Request) {
				_, deleted := fake.calls()
				deletedAtSecondDrain <- deleted
				writer.WriteHeader(http.StatusNoContent)
			})
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

			waitClosed(t, "the job to end", startJob(drainer, rec))

			drains := runner.drains()
			if len(drains) != 2 {
				t.Fatalf("drains = %+v, want two", drains)
			}
			if deleted := <-deletedAtSecondDrain; len(deleted) != 0 {
				t.Fatalf("runner deletes before the second drain = %v, want none", deleted)
			}
			if gap := drains[1].at.Sub(drains[0].at); gap < pause {
				t.Fatalf("second drain came %s after the first, want %s or more", gap, pause)
			}
			if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
				t.Fatalf("record still present after the second drain: %+v", rec)
			}
		})
	}
}

// A redirect from a runner is a failed drain. The job does not send the drain,
// and the runner key, to the new address.
func TestCodeDrainJobFollowsNoRedirect(t *testing.T) {
	shrinkCodeDrainRetryPause(t, 10*time.Millisecond)
	var redirected atomic.Int32
	elsewhere := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	fake := &fakeSandboxControl{}
	runner := newDrainRunner(t, answerStatus(http.StatusNoContent), func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, elsewhere.URL+req.URL.Path, http.StatusTemporaryRedirect)
	})
	drainer, s, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, s, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

	waitClosed(t, "the job to end", startJob(drainer, rec))

	if got := redirected.Load(); got != 0 {
		t.Fatalf("requests to the address of the redirect = %d, want none", got)
	}
	if drains := runner.drains(); len(drains) != 2 {
		t.Fatalf("drains = %+v, want the redirected one and a second one", drains)
	}
}

// The runner key never goes to a runner without https. The job of its sandbox
// logs one error and ends at once.
func TestCodeDrainJobSendsNoDrainToARunnerWithoutHTTPS(t *testing.T) {
	logs := captureDebugLogs(t)
	var requests atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(plain.Close)
	fake := &fakeSandboxControl{}
	drainer, s, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, s, plain.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

	waitClosed(t, "the job to end", startJob(drainer, rec))

	if got := requests.Load(); got != 0 {
		t.Fatalf("requests to the runner without https = %d, want none", got)
	}
	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("runner deletes = %v, want none", deleted)
	}
	_, events := logs()
	if lines := eventsOf(events, "code sandbox drain needs an https runner"); len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["sandbox_id"] != rec.ID {
		t.Fatalf("lines of the runner without https = %v, want one error with the sandbox id", lines)
	}
}

// The drain goes to the host of the runner base and not under its path, like
// the requests that the API sends on for a client.
func TestCodeDrainerSendsTheDrainToTheRootOfTheRunner(t *testing.T) {
	fake := &fakeSandboxControl{}
	runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
	drainer, s, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, s, runner.URL+"/base/", startFakeRunnerControl(t, fake), time.Now().Unix())

	waitClosed(t, "the job to end", startJob(drainer, rec))

	if drains := runner.drains(); len(drains) != 1 || drains[0].path != "/sandboxes/"+rec.ID+"/drain" {
		t.Fatalf("drains = %+v, want one to /sandboxes/%s/drain", drains, rec.ID)
	}
}

// A failed drain makes one debug line with the sandbox id and the status
// code. The line holds no error text, so no address of the runner.
func TestCodeDrainerLogsOnlyTheStatusOfAFailedDrain(t *testing.T) {
	for name, tc := range map[string]struct {
		answer     http.HandlerFunc
		wantStatus float64
	}{
		"503":       {answerStatus(http.StatusServiceUnavailable), http.StatusServiceUnavailable},
		"no answer": {answerNothing, 0},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			runner := newDrainRunner(t, tc.answer)
			drainer, s, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, s, runner.URL, "127.0.0.1:1", time.Now().Unix())
			drainURL, _ := runnerDrainURL(rec)

			if drainer.sandboxDrained(context.Background(), rec.ID, drainURL) {
				t.Fatal("the sandbox counts as drained, want a failed drain")
			}

			text, events := logs()
			lines := eventsOf(events, "code sandbox drain failed")
			if len(lines) != 1 {
				t.Fatalf("lines of the failed drain = %v, want one", lines)
			}
			wantKeys := []string{"level", "msg", "sandbox_id", "status", "time"}
			if keys := slices.Sorted(maps.Keys(lines[0])); !slices.Equal(keys, wantKeys) {
				t.Fatalf("fields of the line = %v, want %v", keys, wantKeys)
			}
			if lines[0]["level"] != "DEBUG" || lines[0]["sandbox_id"] != rec.ID || lines[0]["status"] != tc.wantStatus {
				t.Fatalf("line = %v, want a debug line with the sandbox id and status %v", lines[0], tc.wantStatus)
			}
			if address := runner.Listener.Addr().String(); strings.Contains(text, address) {
				t.Fatalf("the log holds the runner address %s: %s", address, text)
			}
		})
	}
}

// When the delete of a drained sandbox fails, the job keeps the record, logs
// the failure and tries again with a new drain.
func TestCodeDrainJobTriesAFailedDeleteAgain(t *testing.T) {
	shrinkCodeDrainRetryPause(t, 10*time.Millisecond)
	logs := captureDebugLogs(t)
	fake := &fakeSandboxControl{}
	fake.failDeletes(status.Error(codes.Internal, "delete failed"))
	runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	rec := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

	ended := startJob(drainer, rec)

	waitFor(t, "a second drain after the failed delete", func() bool { return len(runner.drains()) >= 2 })
	if mustGet(t, sandboxStore, rec.ID) == nil {
		t.Fatal("record deleted, want it kept while the runner delete fails")
	}
	_, events := logs()
	if lines := eventsOf(events, "delete drained code sandbox failed"); len(lines) == 0 || lines[0]["sandbox_id"] != rec.ID {
		t.Fatalf("lines of the failed delete = %v, want one or more with the sandbox id", lines)
	}

	fake.failDeletes(nil)
	waitClosed(t, "the job to end", ended)
	if rec := mustGet(t, sandboxStore, rec.ID); rec != nil {
		t.Fatalf("record still present after the delete went through: %+v", rec)
	}
}

// The delete runs on the record that the job reads again under the lock. A
// sandbox that is no more draining there stays, and the job ends.
func TestCodeDrainJobKeepsASandboxThatIsNoMoreDraining(t *testing.T) {
	fake := &fakeSandboxControl{}
	runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	notDraining := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), 0)
	outOfDate := *notDraining
	outOfDate.DrainingSince = time.Now().Unix()

	waitClosed(t, "the job to end", startJob(drainer, &outOfDate))

	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("runner deletes = %v, want none", deleted)
	}
	if mustGet(t, sandboxStore, notDraining.ID) == nil {
		t.Fatal("record deleted, want it kept")
	}
	if drains := runner.drains(); len(drains) != 1 {
		t.Fatalf("drains = %+v, want one", drains)
	}
}

// A job ends at the drain timeout of its record. It leaves the drain that the
// runner holds, deletes nothing and logs nothing.
func TestCodeDrainJobEndsAtTheDrainTimeoutWithoutADelete(t *testing.T) {
	logs := captureDebugLogs(t)
	fake := &fakeSandboxControl{}
	left := make(chan struct{})
	runner := newDrainRunner(t, holdDrain(left))
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	// In whole seconds, so the timeout comes 1 to 2 seconds from now.
	drainingSince := time.Now().Add(2*time.Second - codeDrainTimeout).Unix()
	rec := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), drainingSince)

	waitClosed(t, "the job to end", startJob(drainer, rec))

	waitClosed(t, "the runner to see the drainer go away", left)
	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("runner deletes = %v, want none", deleted)
	}
	if mustGet(t, sandboxStore, rec.ID) == nil {
		t.Fatal("record deleted, want it left to the drain timeout sweep")
	}
	if text, _ := logs(); strings.Contains(text, rec.ID) {
		t.Fatalf("the job logged about the sandbox, want no line: %s", text)
	}
}

// Drain returns while the runner holds every drain, and the drains have no
// bound. The deletes that run at the same time have one.
func TestCodeDrainerBoundsTheDeletesNotTheDrains(t *testing.T) {
	const sandboxes = config.CodeDrainDeleteConcurrency + 3

	var drainsInProgress atomic.Int32
	releaseDrains := make(chan struct{})
	runner := newDrainRunner(t, func(writer http.ResponseWriter, req *http.Request) {
		drainsInProgress.Add(1)
		select {
		case <-releaseDrains:
		case <-req.Context().Done():
		}
		writer.WriteHeader(http.StatusNoContent)
	})
	var deletesInProgress, peak atomic.Int32
	releaseDeletes := make(chan struct{})
	fake := &fakeSandboxControl{deleteHook: func(ctx context.Context) {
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
	}}
	controlAddr := startFakeRunnerControl(t, fake)
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	var records []*store.SandboxRecord
	for i := range sandboxes {
		records = append(records, seedDrainingSandboxWithID(t, sandboxStore, staleID(i), runner.URL, controlAddr, time.Now().Unix()))
	}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		drainer.Drain(records)
	}()
	waitClosed(t, "Drain to return", returned)
	waitFor(t, "every drain to be in progress", func() bool { return drainsInProgress.Load() == sandboxes })
	close(releaseDrains)

	waitFor(t, "the deletes to reach their bound", func() bool {
		return deletesInProgress.Load() >= config.CodeDrainDeleteConcurrency
	})
	time.Sleep(100 * time.Millisecond) // room for one more delete to start if unbounded
	if got := peak.Load(); got != config.CodeDrainDeleteConcurrency {
		t.Fatalf("peak of deletes in progress = %d, want %d", got, config.CodeDrainDeleteConcurrency)
	}
	close(releaseDeletes)

	waitFor(t, "every record to go", func() bool {
		left, err := sandboxStore.List(store.KindFilter(store.KindCode))
		return err == nil && len(left) == 0
	})
	if got := peak.Load(); got != config.CodeDrainDeleteConcurrency {
		t.Fatalf("peak of deletes in progress at the end = %d, want %d", got, config.CodeDrainDeleteConcurrency)
	}
}

// When the context of the drainer ends, a job ends where it is. It starts no
// drain and no delete after it sees the end.
func TestCodeDrainJobsEndWithTheContext(t *testing.T) {
	t.Run("while the runner holds the drain", func(t *testing.T) {
		fake := &fakeSandboxControl{}
		left := make(chan struct{})
		runner := newDrainRunner(t, holdDrain(left))
		drainer, s, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, s, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())

		ended := startJob(drainer, rec)
		waitFor(t, "the drain to reach the runner", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		waitClosed(t, "the runner to see the drainer go away", left)
		if _, deleted := fake.calls(); len(deleted) != 0 {
			t.Fatalf("runner deletes = %v, want none", deleted)
		}
	})

	t.Run("while the job waits to send the drain again", func(t *testing.T) {
		runner := newDrainRunner(t, answerStatus(http.StatusServiceUnavailable))
		drainer, s, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, s, runner.URL, "127.0.0.1:1", time.Now().Unix())

		ended := startJob(drainer, rec)
		waitFor(t, "the drain to fail", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		if drains := runner.drains(); len(drains) != 1 {
			t.Fatalf("drains = %+v, want no drain after the context ended", drains)
		}
	})

	t.Run("while the job waits for its turn to delete", func(t *testing.T) {
		releaseDeletes := make(chan struct{})
		var deletesInProgress atomic.Int32
		fake := &fakeSandboxControl{deleteHook: func(context.Context) {
			deletesInProgress.Add(1)
			<-releaseDeletes
		}}
		controlAddr := startFakeRunnerControl(t, fake)
		runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		var deleting []*store.SandboxRecord
		for i := range config.CodeDrainDeleteConcurrency {
			deleting = append(deleting, seedDrainingSandboxWithID(t, sandboxStore, staleID(i), runner.URL, controlAddr, time.Now().Unix()))
		}
		waiting := seedDrainingSandboxWithID(t, sandboxStore, staleID(config.CodeDrainDeleteConcurrency), runner.URL, controlAddr, time.Now().Unix())

		drainer.Drain(deleting)
		waitFor(t, "the deletes to reach their bound", func() bool {
			return deletesInProgress.Load() == config.CodeDrainDeleteConcurrency
		})
		ended := startJob(drainer, waiting)
		waitFor(t, "the drain of the last sandbox", func() bool {
			return len(runner.drains()) == config.CodeDrainDeleteConcurrency+1
		})
		cancel()

		waitClosed(t, "the job to end", ended)
		close(releaseDeletes)
		waitFor(t, "the deletes in progress to end", func() bool {
			_, deleted := fake.calls()
			return len(deleted) == config.CodeDrainDeleteConcurrency
		})
		if _, deleted := fake.calls(); slices.Contains(deleted, waiting.ID) {
			t.Fatalf("runner deletes = %v, want the sandbox that waited left out", deleted)
		}
		if mustGet(t, sandboxStore, waiting.ID) == nil {
			t.Fatal("record of the sandbox that waited deleted, want it kept")
		}
	})

	t.Run("while the job waits for the sandbox lock", func(t *testing.T) {
		logs := captureDebugLogs(t)
		fake := &fakeSandboxControl{}
		runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
		drainer, sandboxStore, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, sandboxStore, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())
		unlock, err := sandboxStore.LockSandbox(context.Background(), rec.ID)
		if err != nil {
			t.Fatalf("lock sandbox: %v", err)
		}
		defer unlock()

		ended := startJob(drainer, rec)
		waitFor(t, "the drain to reach the runner", func() bool { return len(runner.drains()) == 1 })
		cancel()

		waitClosed(t, "the job to end", ended)
		if _, deleted := fake.calls(); len(deleted) != 0 {
			t.Fatalf("runner deletes = %v, want none", deleted)
		}
		if _, events := logs(); len(eventsOf(events, "delete drained code sandbox failed")) != 0 {
			t.Fatalf("the job logged a failed delete, want no line for a delete that the context ended: %v", events)
		}
	})

	t.Run("before the job starts", func(t *testing.T) {
		fake := &fakeSandboxControl{}
		runner := newDrainRunner(t, answerStatus(http.StatusNoContent))
		drainer, s, cancel := newTestCodeDrainer(t)
		rec := seedDrainingSandbox(t, s, runner.URL, startFakeRunnerControl(t, fake), time.Now().Unix())
		cancel()

		waitClosed(t, "the job to end", startJob(drainer, rec))

		if drains := runner.drains(); len(drains) != 0 {
			t.Fatalf("drains = %+v, want none", drains)
		}
		if _, deleted := fake.calls(); len(deleted) != 0 {
			t.Fatalf("runner deletes = %v, want none", deleted)
		}
	})
}

// Without the runner TLS files there is no drainer, so no drain goes out
// without the client certificate. The error tells a file that cannot be read
// from files that are not set.
func TestNewCodeDrainerFailsWithoutItsRunnerTLSFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		breakTLS   func(*config.APIConfig)
		wantNotSet bool
	}{
		"a file is missing": {breakTLS: func(cfg *config.APIConfig) {
			cfg.RunnerControlGRPCClientCertFile = t.TempDir() + "/missing.crt"
		}},
		"no file is set": {wantNotSet: true, breakTLS: func(cfg *config.APIConfig) {
			cfg.RunnerControlGRPCClientCAFile = ""
			cfg.RunnerControlGRPCClientCertFile = ""
			cfg.RunnerControlGRPCClientKeyFile = ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := idleSweepConfig()
			tc.breakTLS(cfg)

			drainer, err := NewCodeDrainer(context.Background(), newSweepStore(t), registry.New(45*time.Second), cfg, nil)

			if err == nil || drainer != nil {
				t.Fatalf("NewCodeDrainer = %v, %v, want an error and no drainer", drainer, err)
			}
			if errors.Is(err, errRunnerTLSNotSet) != tc.wantNotSet {
				t.Fatalf("error = %v, want the files not set error: %t", err, tc.wantNotSet)
			}
		})
	}
}

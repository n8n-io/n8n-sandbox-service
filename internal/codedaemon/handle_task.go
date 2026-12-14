// This file handles POST /tasks: it admits and stages the upload, dispatches
// the task, streams its events until the task ends, and retains its outputs.

package codedaemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

const uploadTimeout = 2 * time.Minute // Total time for reading the request body.

// handleTask admits and stages the upload before dispatching and streaming events.
func (d *Daemon) handleTask(writer http.ResponseWriter, request *http.Request) {
	rc := http.NewResponseController(writer)
	// Multipart EOF does not imply HTTP body EOF. Keep the deadline in place
	// for any unread body that net/http drains after the handler returns.
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	task, mr := d.admit(writer, request)
	if mr == nil {
		return
	}
	defer d.releaseLane()
	defer task.end()
	spec := task.spec
	dir, err := d.stageInputs(mr)
	if err != nil {
		stopUnreadUpload(writer, request)
		if errors.Is(err, errInputLimit) {
			writeTaskRejection(writer, http.StatusRequestEntityTooLarge, "input_limit", "input limit exceeded")
		} else {
			writeTaskRejection(writer, http.StatusBadRequest, "invalid", "could not stage inputs")
		}
		return
	}
	// The handler cleans up unless ownership passes to the output store.
	retained := false
	defer func() {
		if !retained {
			_ = os.RemoveAll(dir) //nolint:gosec // stageInputs creates dir with os.MkdirTemp; the task does not set it.
		}
	}()
	taskRoot, err := os.OpenRoot(dir)
	if err != nil {
		writeTaskRejection(writer, http.StatusServiceUnavailable, "crashed", "could not open task directory")
		return
	}
	defer taskRoot.Close()
	root, err := taskRoot.OpenRoot("out")
	if err != nil {
		writeTaskRejection(writer, http.StatusServiceUnavailable, "crashed", "could not open output directory")
		return
	}
	defer func() {
		if !retained {
			_ = root.Close()
		}
	}()
	stream := newTaskStream(writer)
	taskExecution, err := d.dispatch(request.Context(), task, dir)
	if err != nil {
		slog.Warn("dispatch code task", "task_id", spec.TaskID, "error", err)
		_ = stream.emit(newErrorEvent(spec.TaskID, "crashed", "runtime unavailable"))
		return
	}
	event, ok := d.runTask(request.Context(), spec, stream, taskExecution, root)
	if !ok {
		return
	}
	event, retained = d.publishOutcome(task, dir, taskRoot, root, event)
	_ = stream.emit(event)
}

// dispatch registers the task with the shared runtime and sends the start
// command. The task counts as dispatched once it is registered, so its ID
// stays used even if the send fails.
func (d *Daemon) dispatch(ctx context.Context, task *admittedTask, dir string) (*execution, error) {
	taskExecution, err := d.supervisor.register(ctx, task.id, d.cfg.taskTimeout(task.spec.TimeoutMs))
	if err != nil {
		return nil, err
	}
	task.dispatched()
	if err := taskExecution.start(dir); err != nil {
		return nil, err
	}
	return taskExecution, nil
}

// publishOutcome retains the outputs of a done task unless a DELETE asked to
// remove them, and marks them final. It returns the terminal event and
// whether the output store took ownership of dir and root.
func (d *Daemon) publishOutcome(task *admittedTask, dir string, taskRoot, root *os.Root, event taskEvent) (taskEvent, bool) {
	done, isDone := event.(doneEvent)
	retained := false
	if isDone && len(done.Outputs) > 0 && !task.outputDeletionRequested() {
		event, retained = d.retainOutputs(dir, taskRoot, root, done)
	}
	// A DELETE from now on waits until the terminal event is sent and then
	// removes the outputs, so the event never lists files that are gone.
	if task.beginPublication() {
		d.outputs.remove(task.id)
		if isDone {
			// The outputs are discarded, so a retention failure does not apply.
			done.Outputs, done.OutputExpiresAt = []outputEntry{}, nil
			event = done
		}
	}
	return event, retained
}

// retainOutputs passes the task directory and root to the output store. It
// returns the terminal event and whether the store took ownership.
func (d *Daemon) retainOutputs(dir string, taskRoot, root *os.Root, done doneEvent) (taskEvent, bool) {
	// Retain the task directory only after its staged inputs are removed.
	if err := taskRoot.RemoveAll("in"); err != nil {
		taskError := newErrorEvent(done.TaskID, "crashed", "could not clean up task inputs")
		taskError.Result = inlinedResult(done.Result)
		return taskError, false
	}
	expiresAt, err := d.outputs.add(done.TaskID, dir, root, done.Outputs, d.cfg.OutputTTL)
	if err == nil {
		done.OutputExpiresAt = &expiresAt
		return done, true
	}
	code := "crashed"
	if errors.Is(err, errOutputRetentionLimit) {
		code = "output_limit"
	}
	taskError := newErrorEvent(done.TaskID, code, err.Error())
	taskError.Result = inlinedResult(done.Result)
	return taskError, false
}

// runTask streams updates while the execution watcher runs. It releases the
// execution before returning a terminal event, or returns false if the stream breaks.
func (d *Daemon) runTask(ctx context.Context, spec taskSpec, stream taskStream, taskExecution *execution, root *os.Root) (taskEvent, bool) {
	defer taskExecution.close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Start monitoring before the first HTTP write. The buffered result lets the
	// watcher finish even when the response is blocked.
	finished := make(chan executionOutcome, 1)
	go func() { finished <- taskExecution.watch(ctx) }()
	if stream.emit(newAcceptedEvent(spec.TaskID)) != nil {
		stop()
		<-finished
		return nil, false
	}
	outcome, ok := waitForTask(ctx, spec, stream, stop, finished)
	if !ok {
		return nil, false
	}
	if outcome.code != "" {
		return newErrorEvent(spec.TaskID, outcome.code, outcome.message), true
	}
	return d.resultEvent(spec, root, outcome.result), true
}

// waitForTask sends heartbeats while awaiting the execution outcome. If a
// heartbeat write fails, it stops the task, waits for execution to end, and
// returns no outcome.
func waitForTask(ctx context.Context, spec taskSpec, stream taskStream, stop context.CancelFunc, finished <-chan executionOutcome) (executionOutcome, bool) {
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case outcome := <-finished:
			return outcome, true
		case <-heartbeat.C:
			if stream.emit(newHeartbeatEvent(spec.TaskID)) == nil {
				continue
			}
			// Wait for the watcher to finish before releasing the lane and task files.
			stop()
			<-finished
			return executionOutcome{}, false
		case <-ctx.Done():
			// The watcher stops the task. Daemon shutdown also cancels the
			// request while the stream is still open, so wait for the task
			// and send its terminal event. After a client disconnect, writing
			// that event fails harmlessly.
			return <-finished, true
		}
	}
}

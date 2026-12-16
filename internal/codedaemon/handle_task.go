// This file handles POST /tasks as a pipeline: admit, stage, dispatch,
// stream, publish. The task owns its resources and frees them when it ends.

package codedaemon

import (
	"context"
	"errors"
	"log/slog"
	"mime/multipart"
	"net/http"
	"time"
)

const uploadTimeout = 2 * time.Minute // Total time for reading the request body.

// handleTask runs one task through the pipeline. Each step either passes the
// task on or answers the client and stops.
func (d *Daemon) handleTask(writer http.ResponseWriter, request *http.Request) {
	if !d.gate.enterUnlessDraining() {
		rejectDraining(writer, request)
		return
	}
	defer d.gate.leave()
	rc := http.NewResponseController(writer)
	// Multipart EOF does not imply HTTP body EOF. Keep the deadline in place
	// for any unread body that net/http drains after the handler returns.
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	task, mr := d.admit(writer, request)
	if mr == nil {
		return
	}
	defer task.end()
	if !d.stage(writer, request, task, mr) {
		return
	}
	stream := newTaskStream(writer)
	taskExecution, err := d.dispatch(request.Context(), task)
	if err != nil {
		slog.Warn("dispatch code task", "task_id", task.id, "error", err)
		_ = stream.emit(newErrorEvent(task.id, "crashed", "runtime unavailable"))
		return
	}
	event, ok := d.runTask(request.Context(), task, stream, taskExecution)
	if !ok {
		return
	}
	_ = stream.emit(task.publish(event, &d.outputs, d.cfg.OutputTTL))
}

// stage writes the uploaded inputs into a task directory that the task owns.
// It answers the client and returns false on failure.
func (d *Daemon) stage(writer http.ResponseWriter, request *http.Request, task *admittedTask, mr *multipart.Reader) bool {
	dir, err := d.stageInputs(mr)
	if err != nil {
		stopUnreadUpload(writer, request)
		if errors.Is(err, errInputLimit) {
			writeTaskRejection(writer, http.StatusRequestEntityTooLarge, "input_limit", "input limit exceeded")
		} else {
			writeTaskRejection(writer, http.StatusBadRequest, "invalid", "could not stage inputs")
		}
		return false
	}
	if err := task.attachDir(dir); err != nil {
		writeTaskRejection(writer, http.StatusServiceUnavailable, "crashed", err.Error())
		return false
	}
	return true
}

// dispatch registers the task with the shared runtime and sends the start
// command. The task counts as dispatched once it is registered, so its ID
// stays used even if the send fails.
func (d *Daemon) dispatch(ctx context.Context, task *admittedTask) (*execution, error) {
	taskExecution, err := d.supervisor.register(ctx, task.id, d.cfg.taskTimeout(task.spec.TimeoutMs))
	if err != nil {
		return nil, err
	}
	task.dispatched()
	if err := taskExecution.start(task.dir); err != nil {
		return nil, err
	}
	return taskExecution, nil
}

// runTask streams updates while the execution watcher runs. It releases the
// execution before returning a terminal event, or returns false if the stream breaks.
func (d *Daemon) runTask(ctx context.Context, task *admittedTask, stream taskStream, taskExecution *execution) (taskEvent, bool) {
	defer taskExecution.close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Start monitoring before the first HTTP write. The buffered result lets the
	// watcher finish even when the response is blocked.
	finished := make(chan executionOutcome, 1)
	go func() { finished <- taskExecution.watch(ctx) }()
	if stream.emit(newAcceptedEvent(task.id)) != nil {
		stop()
		<-finished
		return nil, false
	}
	outcome, ok := waitForTask(ctx, task.id, stream, stop, finished)
	if !ok {
		return nil, false
	}
	if outcome.code != "" {
		return newErrorEvent(task.id, outcome.code, outcome.message), true
	}
	return d.resultEvent(task.spec, task.outRoot, outcome.result), true
}

// waitForTask sends heartbeats while awaiting the execution outcome. If a
// heartbeat write fails, it stops the task, waits for execution to end, and
// returns no outcome.
func waitForTask(ctx context.Context, id string, stream taskStream, stop context.CancelFunc, finished <-chan executionOutcome) (executionOutcome, bool) {
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case outcome := <-finished:
			return outcome, true
		case <-heartbeat.C:
			if stream.emit(newHeartbeatEvent(id)) == nil {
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

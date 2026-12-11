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
func (d *Daemon) handleTask(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	// Multipart EOF does not imply HTTP body EOF. Keep the deadline in place
	// for any unread body that net/http drains after the handler returns.
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	t, mr := d.admit(w, r)
	if mr == nil {
		return
	}
	defer t.end()
	if !d.stage(w, r, t, mr) {
		return
	}
	stream := newTaskStream(w)
	x, err := d.dispatch(r.Context(), t)
	if err != nil {
		slog.Warn("dispatch code task", "task_id", t.id, "error", err)
		_ = stream.emit(newErrorEvent(t.id, "crashed", "runtime unavailable"))
		return
	}
	event, ok := d.runTask(r.Context(), t, stream, x)
	if !ok {
		return
	}
	_ = stream.emit(t.publish(event, &d.outputs, d.cfg.OutputTTL))
}

// stage writes the uploaded inputs into a task directory that the task owns.
// It answers the client and returns false on failure.
func (d *Daemon) stage(w http.ResponseWriter, r *http.Request, t *task, mr *multipart.Reader) bool {
	dir, err := d.stageInputs(mr)
	if err != nil {
		stopUnreadUpload(w, r)
		if errors.Is(err, errInputLimit) {
			writeTaskRejection(w, http.StatusRequestEntityTooLarge, "input_limit", "input limit exceeded")
		} else {
			writeTaskRejection(w, http.StatusBadRequest, "invalid", "could not stage inputs")
		}
		return false
	}
	if err := t.attachDir(dir); err != nil {
		writeTaskRejection(w, http.StatusServiceUnavailable, "crashed", err.Error())
		return false
	}
	return true
}

// dispatch registers the task with the shared runtime and sends the start
// command. The task counts as dispatched once it is registered, so its ID
// stays used even if the send fails.
func (d *Daemon) dispatch(ctx context.Context, t *task) (*execution, error) {
	x, err := d.supervisor.register(ctx, t.id, d.cfg.taskTimeout(t.spec.TimeoutMs))
	if err != nil {
		return nil, err
	}
	t.dispatched()
	if err := x.start(t.dir); err != nil {
		return nil, err
	}
	return x, nil
}

// runTask streams updates while the execution watcher runs. It releases the
// execution before returning a terminal event, or returns false if the stream breaks.
func (d *Daemon) runTask(ctx context.Context, t *task, stream taskStream, x *execution) (taskEvent, bool) {
	defer x.close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Start monitoring before the first HTTP write. The buffered result lets the
	// watcher finish even when the response is blocked.
	finished := make(chan executionOutcome, 1)
	go func() { finished <- x.watch(ctx) }()
	if stream.emit(newAcceptedEvent(t.id)) != nil {
		stop()
		<-finished
		return nil, false
	}
	outcome, ok := waitForTask(ctx, t.id, stream, stop, finished)
	if !ok {
		return nil, false
	}
	if outcome.code != "" {
		return newErrorEvent(t.id, outcome.code, outcome.message), true
	}
	return d.resultEvent(t.spec, t.outRoot, outcome.result), true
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

// This file tracks the state of each task ID from admission until its
// terminal event is sent.

package codedaemon

import (
	"context"
	"errors"
)

var errDuplicateTask = errors.New("task ID already used")

// taskState tracks a task ID from admission. Dispatched IDs are never reused.
type taskState int

const (
	taskReserved        taskState = iota // admitted; dispatch not attempted yet
	taskDispatched                       // dispatch attempted; the handler still runs
	taskDeleteRequested                  // like taskDispatched, and a DELETE asked to remove the outputs
	taskPublishing                       // the outputs are final; the terminal event is being sent
	taskFinished                         // the terminal event was sent, or the handler stopped without one
)

// reserveTask rejects task IDs that are already reserved or have been dispatched.
func (d *Daemon) reserveTask(id string) error {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	if _, exists := d.taskStateByID[id]; exists {
		return errDuplicateTask
	}
	d.taskStateByID[id] = taskReserved
	return nil
}

// releaseTask lets an ID be retried only if dispatch was never attempted.
// Otherwise it marks the task finished and wakes DELETEs that wait for the
// terminal event.
func (d *Daemon) releaseTask(id string) {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	if d.taskStateByID[id] == taskReserved {
		delete(d.taskStateByID, id)
		return
	}
	d.taskStateByID[id] = taskFinished
	if published, ok := d.publishedByTaskID[id]; ok {
		close(published)
		delete(d.publishedByTaskID, id)
	}
}

// beginPublication marks a dispatched task's outputs final before its terminal
// event is sent. It returns true if a DELETE asked to remove them before then.
func (d *Daemon) beginPublication(id string) (deleteRequested bool) {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	deleteRequested = d.taskStateByID[id] == taskDeleteRequested
	d.taskStateByID[id] = taskPublishing
	d.publishedByTaskID[id] = make(chan struct{})
	return deleteRequested
}

// awaitPublication waits until the terminal event of a publishing task has
// been sent. It returns false if ctx ends first.
func (d *Daemon) awaitPublication(ctx context.Context, id string) bool {
	d.tasksMu.Lock()
	published, ok := d.publishedByTaskID[id]
	d.tasksMu.Unlock()
	if !ok {
		return true
	}
	select {
	case <-published:
		return true
	case <-ctx.Done():
		return false
	}
}

// markDispatched keeps the ID reserved even if sending the start message fails.
func (d *Daemon) markDispatched(id string) {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	d.taskStateByID[id] = taskDispatched
}

// requestOutputDeletion returns the state of a task for which dispatch was
// attempted. If the outputs are not final yet, it records that they must be
// removed. ok is false for an unknown or undispatched ID.
func (d *Daemon) requestOutputDeletion(id string) (state taskState, ok bool) {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	state, ok = d.taskStateByID[id]
	switch {
	case !ok || state == taskReserved:
		return state, false
	case state == taskDispatched:
		d.taskStateByID[id] = taskDeleteRequested
	}
	return state, true
}

// outputDeletionRequested reports whether a DELETE asked to remove the
// outputs of a task whose handler still runs.
func (d *Daemon) outputDeletionRequested(id string) bool {
	d.tasksMu.Lock()
	defer d.tasksMu.Unlock()
	return d.taskStateByID[id] == taskDeleteRequested
}

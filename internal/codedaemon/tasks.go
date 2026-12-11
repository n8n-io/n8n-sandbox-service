// This file tracks each task ID from admission until its handler ends. A task
// moves through one state at a time; the methods below are its transitions.
//
// Task lifecycle:
//
//	   reserve (admit)
//	        |
//	        v
//	+--------------+  end   ID removed from the registry,
//	|   reserved   |------> so the client can use it again
//	+--------------+
//	        | dispatched
//	        v
//	+--------------+  end (start failed or stream broke)
//	|   running    |---------------------------+
//	+--------------+                           |
//	        | beginPublication                 |
//	        v                                  v
//	+--------------+  end              +--------------+
//	|  publishing  |------------------>|    ended     |  closes ended
//	+--------------+                   +--------------+
//
// What a DELETE does in each state:
//
//   - reserved: not found.
//   - running: records the request. The handler removes the outputs when it
//     publishes them.
//   - publishing, ended: waits for ended, then removes the outputs.

package codedaemon

import (
	"errors"
	"sync"
)

var errDuplicateTask = errors.New("task ID already used")

// taskState is the stage of a task. It only moves forward.
type taskState int

const (
	taskReserved   taskState = iota // admitted; dispatch not attempted yet
	taskRunning                     // dispatch attempted; the handler still runs
	taskPublishing                  // the outputs are final; the terminal event is being sent
	taskEnded                       // the handler is done with the task
)

// deleteDecision tells a DELETE what to do with a task's outputs.
type deleteDecision int

const (
	deleteNotFound         deleteDecision = iota // unknown or undispatched task
	deleteDeferred                               // the handler removes the outputs when it publishes them
	deleteAfterPublication                       // remove the outputs once ended is closed
)

// taskRegistry holds every task ID that was admitted. Dispatched IDs stay
// registered so that they are never reused.
type taskRegistry struct {
	mu        sync.Mutex
	tasksByID map[string]*admittedTask
}

func newTaskRegistry() taskRegistry {
	return taskRegistry{tasksByID: make(map[string]*admittedTask)}
}

// admittedTask is one admitted task. Lock order: admittedTask.mu before taskRegistry.mu.
type admittedTask struct {
	id       string
	spec     taskSpec
	registry *taskRegistry
	ended    chan struct{} // closed when a dispatched task ends

	mu              sync.Mutex
	state           taskState
	deleteRequested bool // a DELETE asked to remove the outputs before they were final
}

// reserve registers a new task. It rejects IDs that are already registered.
func (r *taskRegistry) reserve(spec taskSpec) (*admittedTask, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tasksByID[spec.TaskID]; exists {
		return nil, errDuplicateTask
	}
	t := &admittedTask{id: spec.TaskID, spec: spec, registry: r, ended: make(chan struct{})}
	r.tasksByID[spec.TaskID] = t
	return t, nil
}

// get returns the task with the ID, or nil.
func (r *taskRegistry) get(id string) *admittedTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasksByID[id]
}

// dispatched records that dispatch was attempted. From now on the ID stays
// used, even if sending the start command fails.
func (t *admittedTask) dispatched() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == taskReserved {
		t.state = taskRunning
	}
}

// outputDeletionRequested reports whether a DELETE asked to remove the
// outputs before they were final.
func (t *admittedTask) outputDeletionRequested() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.deleteRequested
}

// beginPublication marks the outputs final before the terminal event is
// sent. It returns true if a DELETE asked to remove them before then.
func (t *admittedTask) beginPublication() (deleteRequested bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state = taskPublishing
	return t.deleteRequested
}

// requestDelete records a DELETE and tells the caller how to handle the
// outputs.
func (t *admittedTask) requestDelete() deleteDecision {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.state {
	case taskReserved:
		return deleteNotFound
	case taskRunning:
		t.deleteRequested = true
		return deleteDeferred
	default:
		return deleteAfterPublication
	}
}

// end is called once when the handler is done with the task. An undispatched
// ID is freed so the client can retry it. Otherwise end wakes DELETEs that
// wait for the terminal event.
func (t *admittedTask) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == taskReserved {
		t.registry.mu.Lock()
		delete(t.registry.tasksByID, t.id)
		t.registry.mu.Unlock()
		return
	}
	t.state = taskEnded
	close(t.ended)
}

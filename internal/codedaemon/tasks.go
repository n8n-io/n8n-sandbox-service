// This file tracks each task from admission until its handler ends. A task
// moves through one state at a time; the methods below are its transitions.
// The task owns its lane, directory, and directory handles, and frees them
// when it ends unless the output store took them.

package codedaemon

import (
	"errors"
	"os"
	"sync"
	"time"
)

var (
	errDuplicateTask = errors.New("task ID already used")
	errOpenTaskDir   = errors.New("could not open task directory")
	errOpenOutputDir = errors.New("could not open output directory")
)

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
	tasksByID map[string]*task
}

func newTaskRegistry() taskRegistry {
	return taskRegistry{tasksByID: make(map[string]*task)}
}

// task is one admitted task. Lock order: task.mu before taskRegistry.mu.
type task struct {
	id       string
	spec     taskSpec
	registry *taskRegistry
	ended    chan struct{} // closed when a dispatched task ends

	// Only the handler goroutine uses these fields.
	lanes    chan struct{} // the daemon's lane semaphore; nil when the task holds no lane
	dir      string        // whole task directory; empty before staging
	taskRoot *os.Root      // handle on dir
	outRoot  *os.Root      // handle on dir/out, used to read results and serve downloads
	retained bool          // the output store owns dir and outRoot

	mu              sync.Mutex
	state           taskState
	deleteRequested bool // a DELETE asked to remove the outputs before they were final
}

// reserve registers a new task. It rejects IDs that are already registered.
func (r *taskRegistry) reserve(spec taskSpec) (*task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tasksByID[spec.TaskID]; exists {
		return nil, errDuplicateTask
	}
	t := &task{id: spec.TaskID, spec: spec, registry: r, ended: make(chan struct{})}
	r.tasksByID[spec.TaskID] = t
	return t, nil
}

// holdLane records that the task holds one token of lanes.
func (t *task) holdLane(lanes chan struct{}) {
	t.lanes = lanes
}

// attachDir takes ownership of a staged task directory and opens its handles.
// On error, the task still owns dir and removes it when it ends.
func (t *task) attachDir(dir string) error {
	t.dir = dir
	taskRoot, err := os.OpenRoot(dir)
	if err != nil {
		return errOpenTaskDir
	}
	t.taskRoot = taskRoot
	outRoot, err := taskRoot.OpenRoot("out")
	if err != nil {
		return errOpenOutputDir
	}
	t.outRoot = outRoot
	return nil
}

// get returns the task with the ID, or nil.
func (r *taskRegistry) get(id string) *task {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasksByID[id]
}

// dispatched records that dispatch was attempted. From now on the ID stays
// used, even if sending the start command fails.
func (t *task) dispatched() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == taskReserved {
		t.state = taskRunning
	}
}

// outputDeletionRequested reports whether a DELETE asked to remove the
// outputs before they were final.
func (t *task) outputDeletionRequested() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.deleteRequested
}

// beginPublication marks the outputs final before the terminal event is
// sent. It returns true if a DELETE asked to remove them before then.
func (t *task) beginPublication() (deleteRequested bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state = taskPublishing
	return t.deleteRequested
}

// requestDelete records a DELETE and tells the caller how to handle the
// outputs.
func (t *task) requestDelete() deleteDecision {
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

// publish retains the outputs of a done task unless a DELETE asked to remove
// them, and marks them final. It returns the terminal event to send.
func (t *task) publish(event taskEvent, store *outputStore, ttl time.Duration) taskEvent {
	done, isDone := event.(doneEvent)
	if isDone && len(done.Outputs) > 0 && !t.outputDeletionRequested() {
		event = t.retainOutputs(done, store, ttl)
	}
	// A DELETE from now on waits until the terminal event is sent and then
	// removes the outputs, so the event never lists files that are gone.
	if t.beginPublication() {
		store.remove(t.id)
		if isDone {
			// The outputs are discarded, so a retention failure does not apply.
			done.Outputs, done.OutputExpiresAt = []outputEntry{}, nil
			event = done
		}
	}
	return event
}

// retainOutputs passes the task directory and output root to the store. It
// returns the terminal event.
func (t *task) retainOutputs(done doneEvent, store *outputStore, ttl time.Duration) taskEvent {
	// Retain the task directory only after its staged inputs are removed.
	if err := t.taskRoot.RemoveAll("in"); err != nil {
		e := newErrorEvent(done.TaskID, "crashed", "could not clean up task inputs")
		e.Result = inlinedResult(done.Result)
		return e
	}
	expiresAt, err := store.add(done.TaskID, t.dir, t.outRoot, done.Outputs, ttl)
	if err == nil {
		t.retained = true
		done.OutputExpiresAt = &expiresAt
		return done
	}
	code := "crashed"
	if errors.Is(err, errOutputRetentionLimit) {
		code = "output_limit"
	}
	e := newErrorEvent(done.TaskID, code, err.Error())
	e.Result = inlinedResult(done.Result)
	return e
}

// end is called once when the handler is done with the task. It frees what
// the task owns, then the lane. An undispatched ID is freed so the client can
// retry it. Otherwise end wakes DELETEs that wait for the terminal event.
// Later calls do nothing.
func (t *task) end() {
	if t.taskRoot != nil {
		_ = t.taskRoot.Close()
	}
	if !t.retained {
		if t.outRoot != nil {
			_ = t.outRoot.Close()
		}
		if t.dir != "" {
			_ = os.RemoveAll(t.dir) //nolint:gosec // stageInputs creates dir with os.MkdirTemp; the task does not set it.
		}
	}
	// A dispatched ID stays registered for the daemon's lifetime. Drop the
	// handles so the entry stays small.
	t.taskRoot, t.outRoot, t.dir = nil, nil, ""
	t.finish()
	if t.lanes != nil {
		<-t.lanes
		t.lanes = nil
	}
}

// finish moves the task to its last state.
func (t *task) finish() {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.state {
	case taskReserved:
		t.registry.mu.Lock()
		delete(t.registry.tasksByID, t.id)
		t.registry.mu.Unlock()
	case taskEnded:
	default:
		t.state = taskEnded
		close(t.ended)
	}
}

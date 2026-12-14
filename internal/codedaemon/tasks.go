// This file tracks each task from admission until its handler ends. A task
// moves through one state at a time; the methods below are its transitions.
//
// Task lifecycle:
//
//	   reserve (admit)
//	        |
//	        v
//	+--------------+  end              +--------------+
//	|   reserved   |------------------>|   released   |  client can reuse the ID
//	+--------------+                   +--------------+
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
//   - reserved or released: not found.
//   - running: records the request. The handler removes the outputs when it
//     publishes them.
//   - publishing: waits for ended, then removes the outputs.
//   - ended: removes the outputs immediately.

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
	taskEnded                       // the handler finished a dispatched task
	taskReleased                    // the handler released an unused ID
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
	tasksByID map[string]*admittedTask // nil keeps a dispatched ID without keeping the task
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

func newTask(spec taskSpec, registry *taskRegistry) *admittedTask {
	return &admittedTask{
		id:       spec.TaskID,
		spec:     spec,
		registry: registry,
		ended:    make(chan struct{}),
		state:    taskReserved,
	}
}

// reserve registers a new task. It rejects IDs that are already registered.
func (r *taskRegistry) reserve(spec taskSpec) (*admittedTask, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tasksByID[spec.TaskID]; exists {
		return nil, errDuplicateTask
	}
	task := newTask(spec, r)
	r.tasksByID[task.id] = task
	return task, nil
}

// holdLane records that the task holds one token of lanes.
func (t *admittedTask) holdLane(lanes chan struct{}) {
	t.lanes = lanes
}

// attachDir takes ownership of a staged task directory and opens its handles.
// On error, the task still owns dir and removes it when it ends.
func (t *admittedTask) attachDir(dir string) error {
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

// requestDelete returns a channel only if DELETE must wait for the handler.
func (r *taskRegistry) requestDelete(id string) (deleteDecision, <-chan struct{}) {
	r.mu.Lock()
	task, known := r.tasksByID[id]
	r.mu.Unlock()
	if !known {
		return deleteNotFound, nil
	}
	if task == nil {
		return deleteAfterPublication, nil
	}
	decision := task.requestDelete()
	if decision == deleteAfterPublication {
		return decision, task.ended
	}
	return decision, nil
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
	case taskReserved, taskReleased:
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
func (t *admittedTask) publish(event taskEvent, store *outputStore, ttl time.Duration) taskEvent {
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
func (t *admittedTask) retainOutputs(done doneEvent, store *outputStore, ttl time.Duration) taskEvent {
	// Retain the task directory only after its staged inputs are removed.
	if err := t.taskRoot.RemoveAll("in"); err != nil {
		taskError := newErrorEvent(done.TaskID, "crashed", "could not clean up task inputs")
		taskError.Result = inlinedResult(done.Result)
		return taskError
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
	taskError := newErrorEvent(done.TaskID, code, err.Error())
	taskError.Result = inlinedResult(done.Result)
	return taskError
}

// Only the handler calls end. Release the lane last so cleanup counts against
// the concurrency limit.
func (t *admittedTask) end() {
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
	t.taskRoot, t.outRoot, t.dir = nil, nil, ""
	t.finish()
	if t.lanes != nil {
		<-t.lanes
		t.lanes = nil
	}
}

// finish releases unused IDs and keeps only the ID of a dispatched task.
func (t *admittedTask) finish() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == taskEnded || t.state == taskReleased {
		return
	}
	t.registry.mu.Lock()
	defer t.registry.mu.Unlock()
	if t.state == taskReserved {
		delete(t.registry.tasksByID, t.id)
		t.state = taskReleased
		return
	}
	t.registry.tasksByID[t.id] = nil
	t.state = taskEnded
	close(t.ended)
}

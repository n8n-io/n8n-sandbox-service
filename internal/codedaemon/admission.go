// This file validates task specs, reserves task IDs, and reserves execution
// lanes before reading input files.

package codedaemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/codetask"
)

const maxSpecBytes = 1 << 10 // 1 KiB

var (
	errSpecTooLarge   = errors.New("task spec too large")
	errInvalidTaskID  = errors.New("invalid task id")
	errInvalidTimeout = errors.New("timeout must be positive")
)

var errDuplicateTask = errors.New("task ID already used")

type taskSpec struct {
	TaskID               string `json:"taskId"`
	InlineResultMaxBytes int64  `json:"inlineResultMaxBytes"` // Requested inline limit; defaults to the daemon cap if unset or out of range.
	TimeoutMs            int64  `json:"timeoutMs"`            // Required execution limit; the service cap applies when it is larger.
}

// admit validates the first multipart part and tries to reserve a lane without
// waiting. On success, the caller holds the lane through upload and execution.
// On rejection, do not advance the multipart reader or close a part: either
// can consume data from the upload being refused.
func (d *Daemon) admit(writer http.ResponseWriter, request *http.Request) (taskSpec, *multipart.Reader) {
	// For HTTP/1, net/http by default reads any unread request body before it
	// writes the response. A rejection would then wait for the whole upload it
	// refuses. Full duplex lets the error go out while the client is still sending.
	if request.ProtoMajor == 1 {
		_ = http.NewResponseController(writer).EnableFullDuplex()
	}
	mr, err := request.MultipartReader()
	if err != nil {
		rejectAdmission(writer, request, "expected multipart/form-data", http.StatusBadRequest)
		return taskSpec{}, nil
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "spec" {
		rejectAdmission(writer, request, "first part must be spec", http.StatusBadRequest)
		return taskSpec{}, nil
	}
	spec, err := readTaskSpec(part)
	if err != nil {
		rejectAdmission(writer, request, "invalid task spec", http.StatusBadRequest)
		return taskSpec{}, nil
	}
	if err := d.reserveTask(spec.TaskID); err != nil {
		stopUnreadUpload(writer, request)
		writeTaskRejection(writer, http.StatusConflict, "duplicate_task", err.Error())
		return taskSpec{}, nil
	}
	// d.lanes is a semaphore: its capacity is the lane count and each token in it
	// is a taken lane. The send succeeds only if a lane is free. With a default
	// case it never blocks, so a full sandbox answers 429 instead of queueing.
	select {
	case d.lanes <- struct{}{}:
		return spec, mr
	default:
		d.releaseTask(spec.TaskID)
		stopUnreadUpload(writer, request)
		writeTaskRejection(writer, http.StatusTooManyRequests, "sandbox_full", "no free lane")
		return taskSpec{}, nil
	}
}

// readTaskSpec reads and decodes the spec part, then validates it.
func readTaskSpec(part io.Reader) (taskSpec, error) {
	// Read one extra byte to distinguish an oversized spec from one at the limit.
	data, err := io.ReadAll(io.LimitReader(part, maxSpecBytes+1))
	if err != nil {
		return taskSpec{}, err
	}
	if len(data) > maxSpecBytes {
		return taskSpec{}, errSpecTooLarge
	}
	var spec taskSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return taskSpec{}, err
	}
	if err := validateTaskSpec(spec); err != nil {
		return taskSpec{}, err
	}
	return spec, nil
}

// validateTaskSpec checks the fields of a decoded spec.
func validateTaskSpec(spec taskSpec) error {
	if !codetask.ValidTaskID(spec.TaskID) {
		return errInvalidTaskID
	}
	if spec.TimeoutMs <= 0 {
		return errInvalidTimeout
	}
	return nil
}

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

// rejectAdmission writes the error without waiting for an unfinished HTTP/1 upload.
func rejectAdmission(writer http.ResponseWriter, request *http.Request, message string, status int) {
	stopUnreadUpload(writer, request)
	http.Error(writer, message, status)
}

func stopUnreadUpload(writer http.ResponseWriter, request *http.Request) {
	if request.ProtoMajor == 1 {
		// Do not drain an unread upload to reuse the connection. net/http can
		// still read during body cleanup after sending the response, so also
		// give those reads an expired deadline.
		writer.Header().Set("Connection", "close")
		rc := http.NewResponseController(writer)
		_ = rc.EnableFullDuplex()
		_ = rc.SetReadDeadline(time.Now())
	}
}

// releaseLane frees one slot and must be called once per successful admission.
func (d *Daemon) releaseLane() { <-d.lanes }

// writeTaskRejection sends a JSON error before the stream so the client gets
// an HTTP error status instead of a terminal event in a successful response.
func writeTaskRejection(writer http.ResponseWriter, status int, code, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(newTaskRejection(code, message))
}

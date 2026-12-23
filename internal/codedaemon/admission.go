// This file validates task specs, reserves task IDs, and reserves execution
// lanes before reading input files.

package codedaemon

import (
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/httperror"
)

const maxSpecBytes = 1 << 10 // 1 KiB

var (
	errSpecTooLarge   = errors.New("task spec too large")
	errInvalidTaskID  = errors.New("invalid task id")
	errInvalidTimeout = errors.New("timeout must be positive")
)

type taskSpec struct {
	TaskID               string `json:"taskId"`
	InlineResultMaxBytes int64  `json:"inlineResultMaxBytes"` // Requested inline limit; defaults to the daemon cap if unset or out of range.
	TimeoutMs            int64  `json:"timeoutMs"`            // Required execution limit; the service cap applies when it is larger.
}

// admit validates the first multipart part, registers the task, and tries to
// reserve a lane without waiting. On success, the task holds the lane through
// upload and execution, and the caller calls task.end when done. On rejection, do not
// advance the multipart reader or close a part: either can consume data from
// the upload being refused.
func (d *Daemon) admit(writer http.ResponseWriter, request *http.Request) (*admittedTask, *multipart.Reader) {
	// For HTTP/1, net/http by default reads any unread request body before it
	// writes the response. A rejection would then wait for the whole upload it
	// refuses. Full duplex lets the error go out while the client is still sending.
	if request.ProtoMajor == 1 {
		_ = http.NewResponseController(writer).EnableFullDuplex()
	}
	mr, err := request.MultipartReader()
	if err != nil {
		rejectAdmission(writer, request, http.StatusBadRequest, "invalid", "expected multipart/form-data")
		return nil, nil
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "spec" {
		rejectAdmission(writer, request, http.StatusBadRequest, "invalid", "first part must be spec")
		return nil, nil
	}
	spec, err := readTaskSpec(part)
	if err != nil {
		rejectAdmission(writer, request, http.StatusBadRequest, "invalid", "invalid task spec")
		return nil, nil
	}
	admitted, err := d.tasks.reserve(spec)
	if err != nil {
		stopUnreadUpload(writer, request)
		writeTaskRejection(writer, http.StatusConflict, "duplicate_task", err.Error())
		return nil, nil
	}
	// d.lanes is a semaphore: its capacity is the lane count and each token in it
	// is a taken lane. The send succeeds only if a lane is free. With a default
	// case it never blocks, so a full sandbox answers 429 instead of queueing.
	select {
	case d.lanes <- struct{}{}:
		admitted.holdLane(d.lanes)
		return admitted, mr
	default:
		admitted.end()
		stopUnreadUpload(writer, request)
		writeTaskRejection(writer, http.StatusTooManyRequests, "sandbox_full", "no free lane")
		return nil, nil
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

// rejectAdmission writes the error without waiting for an unfinished HTTP/1 upload.
func rejectAdmission(writer http.ResponseWriter, request *http.Request, status int, reason, message string) {
	stopUnreadUpload(writer, request)
	writeTaskRejection(writer, status, reason, message)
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

// writeTaskRejection sends a JSON error before the stream so the client gets
// an HTTP error status instead of a terminal event in a successful response.
func writeTaskRejection(writer http.ResponseWriter, status int, reason, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(httperror.Body{Error: message, Code: status, Reason: reason})
}

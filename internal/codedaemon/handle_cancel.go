// This file handles DELETE /tasks/{taskId}.

package codedaemon

import "net/http"

// handleCancel requests cancellation of a running task, or removes the
// retained outputs of a finished task. For a running task, it reports whether
// a cancellation was requested, not whether it succeeded.
func (d *Daemon) handleCancel(writer http.ResponseWriter, request *http.Request) {
	id := request.PathValue("taskId")
	// Record the deletion first: a task can still finish while it is being
	// cancelled, and its outputs must not stay then.
	state, ok := d.requestOutputDeletion(id)
	if d.supervisor.requestCancel(id) {
		writer.WriteHeader(http.StatusAccepted)
		return
	}
	switch {
	case !ok:
		writeTaskRejection(writer, http.StatusNotFound, "not_found", "task not running")
	case state == taskPublishing || state == taskFinished:
		// Remove the outputs only after the terminal event that lists them.
		if !d.awaitPublication(request.Context(), id) {
			http.Error(writer, "daemon shutting down", http.StatusServiceUnavailable)
			return
		}
		d.outputs.remove(id)
		writer.WriteHeader(http.StatusNoContent)
	default:
		// The handler can still publish outputs. It removes them when it
		// marks the task finished.
		writer.WriteHeader(http.StatusAccepted)
	}
}

// This file handles DELETE /tasks/{taskId}.

package codedaemon

import "net/http"

// handleCancel requests cancellation of a running task, or removes the
// retained outputs of a finished task. For a running task, it reports whether
// a cancellation was requested, not whether it succeeded.
func (d *Daemon) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("taskId")
	// Record the deletion first: a task can still finish while it is being
	// cancelled, and its outputs must not stay then.
	state, ok := d.requestOutputDeletion(id)
	if d.supervisor.requestCancel(id) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch {
	case !ok:
		writeTaskRejection(w, http.StatusNotFound, "not_found", "task not running")
	case state == taskPublishing || state == taskFinished:
		// Remove the outputs only after the terminal event that lists them.
		if !d.awaitPublication(r.Context(), id) {
			http.Error(w, "daemon shutting down", http.StatusServiceUnavailable)
			return
		}
		d.outputs.remove(id)
		w.WriteHeader(http.StatusNoContent)
	default:
		// The handler can still publish outputs. It removes them when it
		// marks the task finished.
		w.WriteHeader(http.StatusAccepted)
	}
}

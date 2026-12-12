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
	decision, ended := d.tasks.requestDelete(id)
	switch decision {
	case deleteNotFound:
		writeTaskRejection(w, http.StatusNotFound, "not_found", "task not running")
	case deleteAfterPublication:
		// Remove the outputs only after the terminal event that lists them.
		if ended != nil {
			select {
			case <-ended:
			case <-r.Context().Done():
				http.Error(w, "daemon shutting down", http.StatusServiceUnavailable)
				return
			}
		}
		d.outputs.remove(id)
		w.WriteHeader(http.StatusNoContent)
	case deleteDeferred:
		// Registration can precede dispatch. Only cancel after recording deletion.
		d.supervisor.requestCancel(id)
		w.WriteHeader(http.StatusAccepted)
	}
}

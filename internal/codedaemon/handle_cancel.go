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
	decision := deleteNotFound
	task := d.tasks.get(id)
	if task != nil {
		decision = task.requestDelete()
	}
	if d.supervisor.requestCancel(id) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch decision {
	case deleteNotFound:
		writeTaskRejection(w, http.StatusNotFound, "not_found", "task not running")
	case deleteAfterPublication:
		// Remove the outputs only after the terminal event that lists them.
		select {
		case <-task.ended:
		case <-r.Context().Done():
			http.Error(w, "daemon shutting down", http.StatusServiceUnavailable)
			return
		}
		d.outputs.remove(id)
		w.WriteHeader(http.StatusNoContent)
	case deleteDeferred:
		// The handler can still publish outputs. It removes them when it
		// publishes.
		w.WriteHeader(http.StatusAccepted)
	}
}

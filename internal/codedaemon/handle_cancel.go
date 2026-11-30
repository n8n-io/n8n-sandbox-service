// This file handles DELETE /tasks/{taskId}.

package codedaemon

import "net/http"

// handleCancel requests cancellation of a running task, or removes the
// retained outputs of a finished task. For a running task, it reports whether
// a cancellation was requested, not whether it succeeded.
func (d *Daemon) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("taskId")
	if d.supervisor.requestCancel(id) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	dispatched, finished := d.taskStatus(id)
	switch {
	case !dispatched:
		writeTaskRejection(w, http.StatusNotFound, "not_found", "task not running")
	case !finished:
		// The task ended but its handler can still publish outputs. Removing
		// them now could miss them.
		w.WriteHeader(http.StatusAccepted)
	default:
		d.outputs.remove(id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// This file handles DELETE / and refuses the task requests of a draining
// daemon.

package codedaemon

import (
	"context"
	"net/http"
	"sync"
)

// taskGate counts the task requests in progress. After a drain starts, it
// lets no new task request in.
type taskGate struct {
	mu         sync.Mutex
	inProgress int
	draining   bool
	drained    chan struct{} // Closed when the gate drains and no task request is in progress.
}

func newTaskGate() *taskGate {
	return &taskGate{drained: make(chan struct{})}
}

// enterUnlessDraining lets a task request in, unless the gate is draining. It
// reports whether the request entered. A request that entered must call leave
// when it ends.
func (g *taskGate) enterUnlessDraining() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.draining {
		g.inProgress++
	}
	return !g.draining
}

// leave ends a task request that entered.
func (g *taskGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inProgress--
	if g.draining && g.inProgress == 0 {
		close(g.drained)
	}
}

// drain lets no new task request in from now on. It returns a channel that is
// closed when no task request is in progress. A repeated call returns the
// same channel.
func (g *taskGate) drain() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.draining {
		g.draining = true
		if g.inProgress == 0 {
			close(g.drained)
		}
	}
	return g.drained
}

// handleDrain starts a drain and answers when no task request is in progress,
// the daemon keeps no task outputs and no download of them is in progress.
// The daemon stays draining if the request ends first.
func (d *Daemon) handleDrain(writer http.ResponseWriter, request *http.Request) {
	// A task request retains its outputs before it leaves the gate. So the
	// output store gets no outputs after the gate has drained.
	if closesBefore(request.Context(), d.gate.drain()) && closesBefore(request.Context(), d.outputs.whenEmpty()) {
		writer.WriteHeader(http.StatusNoContent)
	} else {
		writeTaskRejection(writer, http.StatusServiceUnavailable, "drain_interrupted", "drain interrupted")
	}
}

// closesBefore reports whether done is closed before ctx ends.
func closesBefore(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// rejectDraining refuses a task request because the daemon is draining. It
// does not wait for an unfinished HTTP/1 upload.
func rejectDraining(writer http.ResponseWriter, request *http.Request) {
	stopUnreadUpload(writer, request)
	writeTaskRejection(writer, http.StatusGone, "draining", "sandbox is draining")
}

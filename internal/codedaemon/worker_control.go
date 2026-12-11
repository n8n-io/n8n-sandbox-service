// This file reads the runtime's control messages and routes them to the
// worker.

package codedaemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
)

// readControl receives readiness and task results until the control connection fails or closes.
func (w *worker) readControl() {
	scanner := bufio.NewScanner(w.conn)
	scanner.Buffer(make([]byte, 4096), maxControlMessage)
	ready := false
	var stopErr error
	for scanner.Scan() {
		var msg workerMessage
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			stopErr = fmt.Errorf("invalid control message: %w", err)
			break
		}
		switch msg.Type {
		case messageTypeReady:
			if !ready {
				ready = true
				close(w.ready)
			}
		case messageTypeCancelled:
			w.acknowledgeCancel(msg.TaskID)
		case messageTypeDone, messageTypeError:
			w.deliver(msg)
		}
	}
	if err := scanner.Err(); errors.Is(err, bufio.ErrTooLong) {
		stopErr = errControlMessageTooLong
	} else if err != nil {
		stopErr = err
	}
	// A read error after kill comes from closing the connection ourselves.
	if stopErr != nil && !w.isStopped() {
		slog.Warn("stopping code runtime", "error", stopErr)
	}
	w.kill()
}

// Package rootphase holds what a daemon started as root (a Firecracker guest's
// init) does until the runner's volume mount request: serve only /healthz and
// that request, mount the volume drives, and drop root.
package rootphase

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"sync/atomic"

	"github.com/n8n-io/sandbox-service/internal/daemon/volumedrives"
)

// Phase is the root phase of one daemon.
type Phase struct {
	euid       func() int
	exit       func(code int)
	dropRoot   func() error
	afterMount func(volumes []volumedrives.Volume) error

	// mounter is set only in a daemon started as root, which keeps root for the
	// runner's one volume mount request (see mountVolumes).
	mounter *volumedrives.Mounter
	claimed atomic.Bool
}

// New starts the root phase of a daemon. A daemon started as uid 1000 (Docker)
// mounts nothing. dropRoot is called after the mounts, whatever their outcome.
// afterMount, which may be nil, is called after that, for a valid request with
// at least one volume. When it fails, the answer is 500 without a reason, which
// the runner treats as an activation failure.
func New(dropRoot func() error, afterMount func(volumes []volumedrives.Volume) error) *Phase {
	phase := &Phase{euid: os.Geteuid, exit: os.Exit, dropRoot: dropRoot, afterMount: afterMount}
	if phase.runsAsRoot() {
		phase.mounter = volumedrives.NewMounter(volumedrives.System())
	}
	return phase
}

func (phase *Phase) runsAsRoot() bool {
	return phase.euid() == 0
}

// Wrap serves POST /volumes/mount itself and passes the other requests to next.
// While the process runs as root, only GET /healthz goes to next and the rest
// gets 503.
func (phase *Phase) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// The escaped path, as a mux matches it: /volumes%2Fmount must not pass.
		path := request.URL.EscapedPath()
		switch {
		case request.Method == http.MethodPost && path == "/volumes/mount":
			phase.mountVolumes(writer, request)
		case phase.runsAsRoot() && (request.Method != http.MethodGet || path != "/healthz"):
			writeError(writer, http.StatusServiceUnavailable, "waiting for the runner's volume mount request")
		default:
			next.ServeHTTP(writer, request)
		}
	})
}

// mountVolumes serves POST /volumes/mount. In a daemon started as root, the
// first request mounts each of its volume drives on its own and then drops
// root, whatever the outcome; later requests get 409. A daemon that did not
// start as root answers 501.
//
// An empty list gets 204, which older runners expect. A list with volumes gets
// 200 and a volumedrives.Answer: each drive with its outcome and nothing else
// from the guest. An invalid request mounts nothing and gets 400.
func (phase *Phase) mountVolumes(writer http.ResponseWriter, request *http.Request) {
	if phase.mounter == nil {
		writeError(writer, http.StatusNotImplemented, "volumes can only be mounted by a daemon started as root")
		return
	}
	if !phase.claimed.CompareAndSwap(false, true) {
		writeError(writer, http.StatusConflict, "volumes can only be mounted by the first request")
		return
	}
	// Also on a panic: a daemon that keeps root after this request exits. It logs
	// the panic itself, since exiting ends the process before net/http could.
	droppedRoot := false
	defer func() {
		if droppedRoot {
			return
		}
		defer phase.exit(1)
		if recovered := recover(); recovered != nil {
			slog.Error("volume mount request panicked", "panic", recovered, "stack", string(debug.Stack()))
		}
	}()

	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, volumedrives.MaxRequestBytes))
	var volumes []volumedrives.Volume
	if err == nil {
		volumes, err = volumedrives.ParseRequest(body)
	}
	var invalid string
	var outcomes []volumedrives.Outcome
	var mountErr error
	if err != nil {
		invalid = "invalid request body: " + err.Error()
	} else {
		outcomes, mountErr = phase.mounter.MountEach(volumes)
	}

	if err := phase.dropRoot(); err != nil {
		slog.Error("drop root after volume mounts", "err", err, "request_err", invalid, "mount_err", mountErr)
		return
	}
	droppedRoot = true

	if invalid != "" {
		slog.Warn("mount volumes", "status", http.StatusBadRequest, "err", invalid)
		writeError(writer, http.StatusBadRequest, invalid)
		return
	}
	if mountErr != nil {
		slog.Warn("mount volumes", "err", mountErr)
	}
	if len(volumes) == 0 {
		slog.Info("volumes mounted", "count", 0)
		writer.WriteHeader(http.StatusNoContent)
		return
	}
	if phase.afterMount != nil {
		if err := phase.afterMount(volumes); err != nil {
			slog.Error("after volume mounts", "err", err)
			writeError(writer, http.StatusInternalServerError, "volume mount follow-up failed")
			return
		}
	}
	mounted := 0
	for _, outcome := range outcomes {
		if outcome.Mounted {
			mounted++
		}
	}
	slog.Info("volumes mounted", "count", mounted, "failed", len(outcomes)-mounted)
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(writer).Encode(volumedrives.Answer{Volumes: outcomes}); err != nil {
		slog.Warn("write json response", "err", err)
	}
}

func writeError(writer http.ResponseWriter, code int, msg string) {
	body, _ := json.Marshal(struct {
		Error string `json:"error"`
		Code  int    `json:"code"`
	}{msg, code})
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	_, _ = writer.Write(body)
}

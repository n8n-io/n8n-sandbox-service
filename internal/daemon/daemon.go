// Package daemon is the HTTP server inside every sandbox. It runs as an ordinary
// process in a Docker container and as PID 1 in a Firecracker microVM, and
// authenticates nobody unless it is given a token (see daemontoken): otherwise
// only the runner can reach its port.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/n8n-io/sandbox-service/internal/daemon/volumedrives"
	"github.com/n8n-io/sandbox-service/internal/daemontoken"
	"github.com/n8n-io/sandbox-service/internal/safetar"
)

const (
	maxJSONBodyBytes = 1 << 20
)

// DefaultExecTimeout is the timeout an execution gets when its request leaves
// timeout_ms out.
const DefaultExecTimeout = 5 * time.Minute

var errMultipleJSONValues = errors.New("request body must contain a single JSON value")

var defaultExecTimeout = DefaultExecTimeout

type execRequest struct {
	Command   string            `json:"command"`
	Env       map[string]string `json:"env,omitempty"`
	WorkDir   string            `json:"workdir,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
	ExecID    string            `json:"exec_id,omitempty"`
}

type copyRequest struct {
	Src       string `json:"src"`
	Dest      string `json:"dest"`
	Recursive bool   `json:"recursive,omitempty"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

type moveRequest struct {
	Src       string `json:"src"`
	Dest      string `json:"dest"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

type errorResponse struct {
	Error  string `json:"error"`
	Code   int    `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// Handler wraps the daemon HTTP mux and owns the execution manager.
type Handler struct {
	mux  *http.ServeMux
	em   *ExecManager
	euid func() int
	// token, when not empty, is the bearer token every request must carry.
	token string

	// volumes is set only in a daemon started as root, which keeps root for the
	// runner's one volume mount request (see mountVolumes).
	volumes        *volumedrives.Mounter
	volumesClaimed atomic.Bool
	dropRoot       func() error
	exit           func(code int)
}

func (h *Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if !daemontoken.IsAuthorized(request, h.token) {
		writer.Header().Set("WWW-Authenticate", "Bearer")
		writeError(writer, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !h.readyToServe(request) {
		writeError(writer, http.StatusServiceUnavailable, "waiting for the runner's volume mount request")
		return
	}
	h.mux.ServeHTTP(writer, request)
}

// readyToServe reports whether the daemon may serve request. Once it no longer runs
// as root it serves everything. Until then, which in a Firecracker guest lasts
// until the runner's volume mount request, it serves only /healthz and that
// request.
func (h *Handler) readyToServe(request *http.Request) bool {
	if !h.runsAsRoot() {
		return true
	}
	// The escaped path, as the mux matches it: /volumes%2Fmount must not pass.
	path := request.URL.EscapedPath()
	return (request.Method == http.MethodGet && path == "/healthz") ||
		(request.Method == http.MethodPost && path == "/volumes/mount")
}

func (h *Handler) runsAsRoot() bool {
	return h.euid() == 0
}

// Close stops background goroutines owned by the handler.
func (h *Handler) Close() {
	h.em.Close()
}

// Run serves the daemon HTTP API until SIGTERM/SIGINT is received. A token that
// is not empty must be sent as a bearer token with every request.
func Run(listenAddr string, cfg ExecConfig, token string) error {
	handler := NewHandler(cfg)
	handler.token = token
	defer handler.Close()

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-sigCh
		slog.Info("received signal, shutting down", "signal", sig)
		if err := srv.Close(); err != nil {
			slog.Warn("daemon shutdown", "err", err)
		}
	}()

	slog.Info("daemon listening", "addr", listenAddr)
	err := srv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}
	return nil
}

// NewHandler exposes the in-sandbox HTTP API used by the service.
func NewHandler(cfg ExecConfig) *Handler {
	em := NewExecManager(cfg)
	mux := http.NewServeMux()
	handler := &Handler{mux: mux, em: em, euid: os.Geteuid, dropRoot: PrepareSandboxUser, exit: os.Exit}

	// A daemon started as root (Firecracker) keeps root to mount volume drives
	// on the runner's request, then drops it. One started as uid 1000 (Docker)
	// mounts nothing.
	if handler.runsAsRoot() {
		handler.volumes = volumedrives.NewMounter(volumedrives.System())
	}

	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Called by the runner itself; never proxied.
	mux.HandleFunc("POST /volumes/mount", handler.mountVolumes)

	mux.HandleFunc("POST /executions", func(writer http.ResponseWriter, request *http.Request) {
		var req execRequest
		if err := decodeJSONBody(request.Body, &req); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		if req.Command == "" {
			writeError(writer, http.StatusBadRequest, "command is required")
			return
		}

		env := make([]string, 0, len(req.Env))
		for key, value := range req.Env {
			env = append(env, key+"="+value)
		}

		timeout := defaultExecTimeout
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}

		ex := em.GetOrCreate(req.ExecID, req.Command, env, req.WorkDir, timeout)

		if !ex.HasHistory(nil) {
			writeError(writer, http.StatusGone, "execution history is no longer retained")
			return
		}

		writeNdjsonHeader(writer)
		write := ndjsonWriter(writer)
		ex.Follow(request.Context(), nil, write)
	})

	mux.HandleFunc("GET /executions/{exec_id}", func(writer http.ResponseWriter, request *http.Request) {
		after, err := parseAfterParam(request.URL.Query().Get("after"))
		if err != nil {
			writeError(writer, http.StatusBadRequest, "invalid after parameter")
			return
		}

		execID := request.PathValue("exec_id")
		ex := em.Get(execID)
		if ex == nil {
			writeError(writer, http.StatusNotFound, "execution not found")
			return
		}

		follow := request.URL.Query().Get("follow") == "true"

		if !ex.HasHistory(after) {
			writeError(writer, http.StatusGone, "requested event history is no longer retained")
			return
		}

		// Best-effort preflight before committing the 200/NDJSON response. There is
		// still a narrow race where history can be trimmed between this check and the
		// subsequent Snapshot/Follow call, in which case the client may observe a 200
		// with an incomplete stream instead of a 410. We consider that window very
		// low probability in practice and accept it for now.
		writeNdjsonHeader(writer)
		write := ndjsonWriter(writer)

		if follow {
			ex.Follow(request.Context(), after, write)
		} else {
			events, ok := ex.Snapshot(after)
			if !ok {
				errData, _ := json.Marshal(newErrorResponse("requested event history is no longer retained"))
				write(errData)
				return
			}
			for _, data := range events {
				write(data)
			}
		}
	})

	mux.HandleFunc("DELETE /executions/{exec_id}", func(writer http.ResponseWriter, request *http.Request) {
		execID := request.PathValue("exec_id")
		em.Delete(execID)
		writer.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /files", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			path = "/"
		}

		files, err := HandleFileList(path, request.URL.Query().Get("recursive") == "true", request.URL.Query().Get("extension"))
		if err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writeJSON(writer, http.StatusOK, files)
	})

	mux.HandleFunc("GET /files/content", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing file path")
			return
		}

		resolved := resolvePath(path)
		file, err := os.Open(resolved)
		if err != nil {
			err = fmt.Errorf("file_read open %s: %w", resolved, err)
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		defer file.Close()

		writer.Header().Set("Content-Type", "application/octet-stream")
		if request.Method == http.MethodHead {
			// A HEAD reads no file. A directory goes on: its first read fails, as for a GET.
			if info, err := file.Stat(); err != nil || !info.IsDir() {
				return
			}
		}
		written, err := io.Copy(writer, file)
		if err == nil {
			return
		}
		if written > 0 {
			// The 200 is already sent: cut the connection so the client sees a short response.
			panic(http.ErrAbortHandler)
		}
		err = fmt.Errorf("file_read read %s: %w", resolved, err)
		writeError(writer, fileOpStatusCode(err), err.Error())
	})

	mux.HandleFunc("PUT /files", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing file path")
			return
		}

		data, err := io.ReadAll(request.Body)
		if err != nil {
			writeError(writer, http.StatusBadRequest, "failed to read request body: "+err.Error())
			return
		}

		overwrite := request.URL.Query().Get("overwrite") != "false"
		if err := HandleFileWrite(path, data, 0, overwrite); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("POST /files", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing file path")
			return
		}

		data, err := io.ReadAll(request.Body)
		if err != nil {
			writeError(writer, http.StatusBadRequest, "failed to read request body: "+err.Error())
			return
		}

		if err := HandleFileAppend(path, data); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("POST /files/archive", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing directory path")
			return
		}

		res, err := HandleFileArchive(path, request.Body)
		if err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writeJSON(writer, http.StatusOK, res)
	})

	mux.HandleFunc("DELETE /files", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing file path")
			return
		}

		if err := HandleFileDelete(path, request.URL.Query().Get("recursive") == "true", request.URL.Query().Get("force") == "true"); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /files/copy", func(writer http.ResponseWriter, request *http.Request) {
		var req copyRequest
		if err := decodeJSONBody(request.Body, &req); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		if req.Src == "" || req.Dest == "" {
			writeError(writer, http.StatusBadRequest, "src and dest are required")
			return
		}

		if err := HandleFileCopy(req.Src, req.Dest, req.Recursive, req.Overwrite); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("POST /files/move", func(writer http.ResponseWriter, request *http.Request) {
		var req moveRequest
		if err := decodeJSONBody(request.Body, &req); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		if req.Src == "" || req.Dest == "" {
			writeError(writer, http.StatusBadRequest, "src and dest are required")
			return
		}

		if err := HandleFileMove(req.Src, req.Dest, req.Overwrite); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("POST /mkdir", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing directory path")
			return
		}

		if err := HandleFileMkdir(path, request.URL.Query().Get("recursive") == "true"); err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writer.WriteHeader(http.StatusCreated)
	})

	mux.HandleFunc("GET /stat", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		if path == "" {
			writeError(writer, http.StatusBadRequest, "missing file path")
			return
		}

		stat, err := HandleFileStat(path)
		if err != nil {
			writeError(writer, fileOpStatusCode(err), err.Error())
			return
		}
		writeJSON(writer, http.StatusOK, stat)
	})

	return handler
}

func writeError(writer http.ResponseWriter, code int, msg string) {
	body, err := json.Marshal(errorResponse{Error: msg, Code: code})
	if err != nil {
		body = []byte(`{"error":"internal error","code":500}`)
		code = http.StatusInternalServerError
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	_, _ = writer.Write(body)
}

func writeJSON(writer http.ResponseWriter, code int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		slog.Warn("write json response", "err", err)
	}
}

func decodeJSONBody(body io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(body, maxJSONBodyBytes))
	if err := dec.Decode(dst); err != nil {
		return err
	}

	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errMultipleJSONValues
		}
		return err
	}
	return nil
}

func fileOpStatusCode(err error) int {
	if errors.Is(err, safetar.ErrInvalid) {
		return http.StatusBadRequest
	}
	// The os package does not export the error an os.Root returns for a path
	// that leaves it, and can nest it in more than one PathError.
	var pathErr *fs.PathError
	for inner := err; errors.As(inner, &pathErr); {
		inner = pathErr.Err
	}
	if pathErr != nil && pathErr.Err.Error() == "path escapes from parent" {
		return http.StatusBadRequest
	}
	var opErr *fileOpError
	switch {
	case errors.As(err, &opErr):
		return opErr.status
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOTEMPTY),
		errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func writeNdjsonHeader(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "application/x-ndjson")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

func ndjsonWriter(writer http.ResponseWriter) func([]byte) {
	flusher, _ := writer.(http.Flusher)
	return func(data []byte) {
		if _, err := writer.Write(data); err != nil { //nolint:gosec // The response is application/x-ndjson with nosniff, not HTML.
			slog.Warn("write exec event", "err", err)
			return
		}
		if _, err := writer.Write([]byte{'\n'}); err != nil {
			slog.Warn("write exec event newline", "err", err)
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// parseAfterParam parses the "after" query parameter. Returns nil when the
// parameter is absent (meaning "all events"), or a pointer to the parsed value.
func parseAfterParam(value string) (*uint64, error) {
	if value == "" {
		return nil, nil
	}
	after, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return nil, err
	}
	return &after, nil
}

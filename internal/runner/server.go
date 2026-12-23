// Package runner is the runtime-agnostic runner process: the HTTP router the API
// proxies sandbox requests to, and the SandboxControl gRPC server.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// NewRouter creates the HTTP handler for sandbox operations. If rec is
// enabled, its /metrics handler is mounted and HTTPMiddleware wraps the chain.
func NewRouter(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.Handler {
	mux := http.NewServeMux()

	livenessHandler := func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"status":"ok"}`))
	}

	mux.HandleFunc("GET /healthz", livenessHandler)
	mux.HandleFunc("GET /livez", livenessHandler)
	mux.HandleFunc("GET /readyz", func(writer http.ResponseWriter, request *http.Request) {
		ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
		defer cancel()

		if err := rt.Ready(ctx); err != nil {
			writeError(writer, http.StatusServiceUnavailable, err.Error())
			return
		}

		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"status":"ok"}`))
	})

	if rec.Enabled() {
		mux.Handle("GET /metrics", metrics.Handler(rec.Registry()))
	}

	mux.HandleFunc("GET /sandboxes/{id}", GetSandbox(rt))

	// Proxy exec, files, mkdir, stat to daemon
	limitSandbox := sandboxLimit(limits.NewKeyedLimiter(cfg.MaxInflightPerSandbox), rec)
	// Execution DELETEs have a limit of their own, so work can be cancelled
	// while the sandbox's other requests fill theirs. Turning the sandbox limit
	// off turns this one off too.
	maxDeletes := 0
	if cfg.MaxInflightPerSandbox > 0 {
		maxDeletes = maxExecutionDeletesPerSandbox
	}
	limitSandboxDeletes := sandboxLimit(limits.NewKeyedLimiter(maxDeletes), rec)
	proxy := limitSandbox(ProxyHandler(rt, cfg, rec))
	uploadProxy := limitSandbox(UploadProxyHandler(rt, cfg, rec))

	mux.HandleFunc("POST /sandboxes/{id}/executions", limitSandbox(ExecProxyHandler(rt, cfg, rec)))
	mux.HandleFunc("GET /sandboxes/{id}/executions/{exec_id}", proxy)
	mux.HandleFunc("DELETE /sandboxes/{id}/executions/{exec_id}", limitSandboxDeletes(DeleteExecutionHandler(rt, cfg, rec)))
	mux.HandleFunc("POST /sandboxes/{id}/files/copy", proxy)
	mux.HandleFunc("POST /sandboxes/{id}/files/move", proxy)
	mux.HandleFunc("GET /sandboxes/{id}/files", proxy)
	mux.HandleFunc("GET /sandboxes/{id}/files/content", proxy)
	mux.HandleFunc("PUT /sandboxes/{id}/files", uploadProxy)
	mux.HandleFunc("POST /sandboxes/{id}/files", uploadProxy)
	mux.HandleFunc("POST /sandboxes/{id}/files/archive", uploadProxy)
	mux.HandleFunc("DELETE /sandboxes/{id}/files", proxy)
	mux.HandleFunc("POST /sandboxes/{id}/mkdir", proxy)
	mux.HandleFunc("GET /sandboxes/{id}/stat", proxy)
	mux.HandleFunc("POST /sandboxes/{id}/tasks", limitSandbox(TaskProxyHandler(rt, cfg, rec)))
	mux.HandleFunc("DELETE /sandboxes/{id}/tasks/{task_id}", limitSandboxDeletes(DeleteTaskHandler(rt, cfg, rec)))
	mux.HandleFunc("GET /sandboxes/{id}/tasks/{task_id}/outputs/{path...}", proxy)

	// Apply middleware (outermost first)
	var handler http.Handler = mux
	if rec.Enabled() {
		handler = metrics.HTTPMiddleware(rec)(handler)
	}
	handler = AuthMiddleware(cfg.APIKeys)(handler)
	handler = publicPaths.RejectOtherMethods(handler)
	handler = LoggingMiddleware(handler)
	handler = RecoveryMiddleware(handler)

	return handler
}

func writeJSON(writer http.ResponseWriter, status int, data any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(data)
}

func writeError(writer http.ResponseWriter, status int, message string) {
	writeJSON(writer, status, map[string]string{"error": message})
}

// failureLevel is level, or Info when the client has gone: that is not a failure
// of the runner.
func failureLevel(request *http.Request, level slog.Level) slog.Level {
	if errors.Is(request.Context().Err(), context.Canceled) {
		return slog.LevelInfo
	}
	return level
}

// writeInternalError answers a failed operation with message, a fixed text that
// says what failed. The API relays the body to its client and the text of err
// can hold internal details, so only the log gets it.
func writeInternalError(writer http.ResponseWriter, request *http.Request, status int, message string, err error) {
	slog.Log(request.Context(), failureLevel(request, slog.LevelError), message, "sandbox_id", request.PathValue("id"), "error", err)
	writeError(writer, status, message)
}

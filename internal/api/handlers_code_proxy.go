// This file proxies code sandbox requests from the API to the runner.

package api

import (
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/obs"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

// codeProxyRoute says how codeSandboxProxyHandler treats a route.
type codeProxyRoute struct {
	// runnerSuffix is the path on the runner after /sandboxes/{id}.
	runnerSuffix string
	// maxBody caps the request body.
	maxBody int64
	// withTaskID adds the {taskId} path value to runnerSuffix, after a check.
	withTaskID bool
	// withOutputFile adds the {taskId} and {path} path values to runnerSuffix.
	withOutputFile bool
	// refusesDraining answers 410 when the sandbox is draining.
	refusesDraining bool
}

// outputFileSuffix returns the path of a task output file after runnerSuffix.
// It reports false when the task ID or the file path of request is not valid.
func outputFileSuffix(request *http.Request) (string, bool) {
	taskID, filePath := request.PathValue("taskId"), request.PathValue("path")
	if !codetask.ValidTaskID(taskID) || !codetask.ValidFilePath(filePath) {
		return "", false
	}
	return "/" + taskID + "/outputs/" + filePath, true
}

// codeSandboxProxyHandler proxies code sandbox routes to the sandbox's runner.
// It has no cordon check; docs/architecture.md tells why.
func codeSandboxProxyHandler(sandboxStore codeSandboxStore, cfg *config.APIConfig, transport http.RoundTripper, activity *ActivityRecorder) func(codeProxyRoute) http.HandlerFunc {
	return func(route codeProxyRoute) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			id := request.PathValue("id")
			if !isValidUUID(id) {
				writeError(writer, http.StatusBadRequest, "invalid sandbox id")
				return
			}
			runnerSuffix := route.runnerSuffix
			if route.withTaskID {
				taskID := request.PathValue("taskId")
				if !codetask.ValidTaskID(taskID) {
					writeError(writer, http.StatusBadRequest, "invalid task id")
					return
				}
				runnerSuffix += "/" + taskID
			}
			if route.withOutputFile {
				suffix, ok := outputFileSuffix(request)
				if !ok {
					writeError(writer, http.StatusBadRequest, "invalid task id or output path")
					return
				}
				runnerSuffix += suffix
			}

			rec, err := sandboxStore.GetCodeSandbox(id)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the sandbox", err)
				return
			}
			if rec == nil || !canAccessSandbox(request, rec) || isPastIdleDeleteWindow(rec, cfg, time.Now().Unix()) {
				writeError(writer, http.StatusNotFound, "sandbox not found")
				return
			}

			setCodeScope(writer, rec.Group)
			fields := obs.FieldsFrom(request.Context())
			fields.Add("sandbox_id", id, "runner_id", rec.RunnerID)

			if route.refusesDraining && rec.IsDraining() {
				// The refusal reaches the client while the client is still
				// uploading.
				early := sandboxproxy.StartEarlyReply(writer, request)
				early.Refuse()
				writeError(writer, http.StatusGone, "sandbox is draining")
				early.StopReading()
				return
			}

			targetURL, ok := runnerTarget(writer, rec)
			if !ok {
				return
			}
			// A refusal from the runner reaches the client while the client is
			// still uploading.
			early := sandboxproxy.StartEarlyReply(writer, request)
			request.Body = http.MaxBytesReader(writer, request.Body, route.maxBody)

			// The runner serves every kind under /sandboxes/{id}.
			out := request.WithContext(request.Context())
			runnerURL := *request.URL
			runnerURL.Path = "/sandboxes/" + id + runnerSuffix
			runnerURL.RawPath = ""
			out.URL = &runnerURL

			var onResponse func(*http.Response)
			if request.Method == http.MethodDelete {
				onResponse = runnerResponseHook(sandboxStore, activity, rec, fields)
			} else {
				// Uploads and output reads can take longer than the idle window
				// before the runner sends headers.
				confirm, end := activity.trackRequest(rec)
				defer end()
				upstreamStart := time.Now()
				onResponse = func(resp *http.Response) {
					fields.Add("ttfb_ms", time.Since(upstreamStart).Milliseconds())
					if reapSandboxIfRunnerGone(sandboxStore, id, resp) || resp.StatusCode >= http.StatusInternalServerError {
						end()
						return
					}
					confirm()
				}
			}
			proxy := newRunnerReverseProxy(targetURL, cfg.RunnerAPIKey, transport, onResponse)
			modifyResponse, errorHandler := proxy.ModifyResponse, proxy.ErrorHandler
			proxy.ModifyResponse = func(resp *http.Response) error {
				if resp.StatusCode >= 300 {
					early.RefuseResponse(resp)
				}
				return modifyResponse(resp)
			}
			proxy.ErrorHandler = func(errorWriter http.ResponseWriter, errorRequest *http.Request, err error) {
				early.Refuse()
				errorHandler(errorWriter, errorRequest, err)
				early.StopReading()
			}
			proxy.ServeHTTP(writer, out)
		}
	}
}

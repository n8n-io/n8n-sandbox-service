// This file serves the admin route that forwards a request for the scaler
// policy to the scaler service.

package api

import (
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// scalerForwardTimeout bounds the forwarded GET .../policy call. Fixed, not
// configurable.
const scalerForwardTimeout = 5 * time.Second

// scalerMaxBodyBytes caps the relayed policy body. The real one is well under 1 KiB.
const scalerMaxBodyBytes = 1 << 20

// handleGetScaler forwards to cfg.ScalerURL + "/policy". On a 200 it relays the
// body and Content-Type; any other outcome is reported as 503.
func handleGetScaler(cfg *config.APIConfig) http.HandlerFunc {
	client := &http.Client{Timeout: scalerForwardTimeout, CheckRedirect: runnerruntime.RefuseRedirect}
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdmin(writer, request) {
			return
		}
		if cfg.ScalerURL == "" {
			writeError(writer, http.StatusServiceUnavailable, "scaler not configured")
			return
		}

		req, err := http.NewRequestWithContext(request.Context(), http.MethodGet, cfg.ScalerURL+"/policy", nil)
		if err != nil {
			slog.ErrorContext(request.Context(), "scaler proxy: build request", "error", err)
			writeError(writer, http.StatusServiceUnavailable, "scaler unavailable")
			return
		}
		// The scaler authenticates its own callers. The admin's X-Api-Key stays here.
		if auth := request.Header.Get("Authorization"); auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := client.Do(req)
		if err != nil {
			slog.WarnContext(request.Context(), "scaler proxy: request failed", "error", err)
			writeError(writer, http.StatusServiceUnavailable, "scaler unavailable")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			slog.WarnContext(request.Context(), "scaler proxy: unexpected status", "status", resp.StatusCode)
			writeError(writer, http.StatusServiceUnavailable, "scaler unavailable")
			return
		}

		// Read the whole body before replying: the client timeout also covers the
		// body, so a slow scaler must fail as a 503, not as a truncated 200.
		body, err := io.ReadAll(io.LimitReader(resp.Body, scalerMaxBodyBytes+1))
		if err != nil || len(body) > scalerMaxBodyBytes {
			slog.WarnContext(request.Context(), "scaler proxy: read body", "error", err, "bytes", len(body))
			writeError(writer, http.StatusServiceUnavailable, "scaler unavailable")
			return
		}

		if ct := resp.Header.Get("Content-Type"); ct != "" {
			writer.Header().Set("Content-Type", ct)
		}
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(body)
	}
}

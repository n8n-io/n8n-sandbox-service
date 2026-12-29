// Define the JSON error body and the helpers that write error and JSON
// responses. Remove internal sandbox paths from error responses.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

var sandboxPathRe = regexp.MustCompile(`/var/sandboxes/[0-9a-f-]+/(?:rootfs|merged|upper|work|socket)`)

// APIError is the JSON body returned for error responses. Reason is set only
// on errors a client has to tell apart from others with the same status.
type APIError struct {
	Error  string `json:"error"`
	Code   int    `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// sanitizeError strips internal filesystem paths from error messages so they
// are not leaked to API callers.
func sanitizeError(msg string) string {
	// Strip sandbox-internal filesystem prefixes.
	msg = sandboxPathRe.ReplaceAllString(msg, "")
	// Replace /sandbox/ prefix with /
	msg = strings.ReplaceAll(msg, "/sandbox/", "/")
	return msg
}

func writeError(writer http.ResponseWriter, code int, msg string) {
	writeErrorReason(writer, code, msg, "")
}

// writeErrorReason is writeError with a machine-readable reason in the body.
func writeErrorReason(writer http.ResponseWriter, code int, msg, reason string) {
	sanitized := sanitizeError(msg)
	if sanitized != msg {
		slog.Debug("sanitized error message", "original", msg, "sanitized", sanitized)
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	if err := json.NewEncoder(writer).Encode(APIError{Error: sanitized, Code: code, Reason: reason}); err != nil {
		slog.Warn("write error response", "err", err)
	}
}

// writeInternalError answers a failed operation with message, a fixed text that
// says what failed. The text of err can hold internal details, so only the log
// gets it. A client that has gone is not a failure of the service.
func writeInternalError(writer http.ResponseWriter, request *http.Request, code int, message string, err error, logAttrs ...any) {
	level := slog.LevelError
	if errors.Is(request.Context().Err(), context.Canceled) {
		level = slog.LevelInfo
	}
	slog.Log(request.Context(), level, message, append([]any{"error", err}, logAttrs...)...)
	writeError(writer, code, message)
}

func writeJSON(writer http.ResponseWriter, code int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		slog.Warn("write json response", "err", err)
	}
}

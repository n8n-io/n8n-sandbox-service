// This file defines the JSON error body and the helpers that write error and
// JSON responses. It removes internal sandbox paths from error responses.

package api

import (
	"encoding/json"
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

func writeJSON(writer http.ResponseWriter, code int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		slog.Warn("write json response", "err", err)
	}
}

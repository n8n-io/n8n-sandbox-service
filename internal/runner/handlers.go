// This file serves the route that answers with one sandbox when the runtime
// knows it, and 404 when it does not.

package runner

import (
	"errors"
	"net/http"
	"regexp"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ContainerResponse is the JSON response for sandbox operations.
type ContainerResponse struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	LastActiveAt int64  `json:"last_active_at"`
	IP           string `json:"ip,omitempty"`
}

// GetSandbox handles GET /sandboxes/{id}
func GetSandbox(rt runnerruntime.Runtime) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		sandboxID := request.PathValue("id")
		if !isValidID(sandboxID) {
			writeError(writer, http.StatusBadRequest, "invalid sandbox id")
			return
		}

		if _, err := rt.GetSandboxInfo(request.Context(), sandboxID); err != nil {
			if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
				writeSandboxNotFound(writer)
			} else {
				writeError(writer, http.StatusInternalServerError, err.Error())
			}
			return
		}

		resp := &ContainerResponse{
			ID:     sandboxID,
			Status: "running",
		}
		writeJSON(writer, http.StatusOK, resp)
	}
}

// isValidID checks that the sandbox ID is a valid UUID.
func isValidID(id string) bool {
	return id != "" && uuidRegex.MatchString(id)
}

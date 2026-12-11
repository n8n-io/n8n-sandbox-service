// This file serves the routes that delete code sandboxes, by id and by name.

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

// handleDeleteCodeSandbox handles DELETE /code/sandboxes/{id}. It deletes the
// sandbox, draining or not, and stops all its tasks.
func handleDeleteCodeSandbox(sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid sandbox id")
			return
		}
		obs.FieldsFrom(request.Context()).Add("sandbox_id", id)

		deleted, err := deleteCodeSandbox(request.Context(), sandboxStore, reg, cfg, id, func(rec *store.SandboxRecord) bool {
			return canAccessSandbox(request, rec)
		})
		if err != nil {
			writeCodeDeleteError(writer, err)
			return
		}
		if !deleted {
			// The same 404 for missing and inaccessible sandboxes, so a
			// tenant cannot find the sandboxes of other tenants.
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}
		writer.WriteHeader(http.StatusNoContent)
		success = true
	}
}

// handleDeleteCodeSandboxByName handles DELETE /code/sandboxes/names/{name}.
// It deletes all code sandboxes of the caller's tenant that have the name,
// draining ones too, and stops all their tasks. It tries each sandbox even
// when one fails, so a retry has less left to do.
func handleDeleteCodeSandboxByName(sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		tenantID, ok := requireCodeSandboxTenant(writer, request)
		if !ok {
			return
		}

		name := request.PathValue("name")
		if !isValidCodeName(name) {
			writeError(writer, http.StatusBadRequest, "invalid name")
			return
		}

		recs, err := sandboxStore.ListCodeSandboxesByName(tenantID, name)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err.Error())
			return
		}

		var deletedIDs []string
		var firstErr error
		for _, found := range recs {
			if err := request.Context().Err(); err != nil {
				// The client has gone. The deletes that started are done. Do
				// not report success, because sandboxes can remain.
				if firstErr == nil {
					firstErr = err
				}
				break
			}
			deleted, err := deleteCodeSandbox(request.Context(), sandboxStore, reg, cfg, found.ID, func(rec *store.SandboxRecord) bool {
				return rec.TenantID == tenantID && rec.Name == name
			})
			if err != nil {
				slog.ErrorContext(request.Context(), "delete code sandbox by name failed",
					"sandbox_id", found.ID, "runner_id", found.RunnerID, "error", err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if deleted {
				deletedIDs = append(deletedIDs, found.ID)
			}
		}
		obs.FieldsFrom(request.Context()).Add("sandbox_ids", deletedIDs)
		if firstErr != nil {
			writeCodeDeleteError(writer, firstErr)
			return
		}
		if len(deletedIDs) == 0 {
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}
		writer.WriteHeader(http.StatusNoContent)
		success = true
	}
}

// requireCodeSandboxTenant returns the tenant of the caller. It answers 401
// without an identity and 403 for a role other than admin or tenant. Then ok
// is false.
func requireCodeSandboxTenant(writer http.ResponseWriter, request *http.Request) (tenantID string, ok bool) {
	authID, authenticated := authFromContext(request.Context())
	if !authenticated {
		writeError(writer, http.StatusUnauthorized, "invalid API key")
		return "", false
	}
	// Admin keys share the admin pseudo-tenant, which must never apply to
	// a role other than admin.
	switch authID.Role {
	case roleAdmin:
		return store.AdminTenantID, true
	case roleTenant:
		return authID.TenantID, true
	default:
		writeError(writer, http.StatusForbidden, "sandbox access requires an admin or tenant API key")
		return "", false
	}
}

func writeCodeDeleteError(writer http.ResponseWriter, err error) {
	var runnerErr *codeRunnerDeleteError
	if errors.As(err, &runnerErr) {
		writeError(writer, http.StatusBadGateway, "failed to delete sandbox: "+runnerErr.err.Error())
		return
	}
	writeError(writer, http.StatusInternalServerError, err.Error())
}

// codeRunnerDeleteError is a failed delete of a code sandbox on its runner.
type codeRunnerDeleteError struct{ err error }

func (e *codeRunnerDeleteError) Error() string { return "runner delete: " + e.err.Error() }

func (e *codeRunnerDeleteError) Unwrap() error { return e.err }

// deleteCodeSandbox locks the code sandbox id and reads its record again.
// When the record exists and shouldDelete returns true for it, it deletes the
// sandbox on its runner, which stops all its tasks, and then deletes the
// record. It reports whether it deleted the sandbox. Once the delete starts,
// it goes on without ctx's cancellation, so a caller that goes away does not
// leave the sandbox half deleted. ctx's deadline still applies.
func deleteCodeSandbox(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, id string, shouldDelete func(*store.SandboxRecord) bool) (bool, error) {
	unlock, err := sandboxStore.LockSandbox(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	rec, err := sandboxStore.GetCodeSandbox(id)
	if err != nil {
		return false, err
	}
	if rec == nil || !shouldDelete(rec) {
		return false, nil
	}
	deadline := time.Now().Add(runnerLifecycleBudget)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	deleteCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	if err := runnerctl.DeleteSandbox(deleteCtx, resolveControlAddr(rec, reg), cfg.RunnerAPIKey, runnerControlTLS(cfg), rec.ID); err != nil {
		return false, &codeRunnerDeleteError{err: err}
	}
	if err := sandboxStore.Delete(rec.ID); err != nil {
		return false, err
	}
	return true, nil
}

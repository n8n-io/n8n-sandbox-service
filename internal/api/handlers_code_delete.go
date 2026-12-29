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

// codeDeleteStore is the store of the routes that delete code sandboxes by
// id and by name.
type codeDeleteStore interface {
	codeSandboxStore
	SetCodeSandboxDraining(ctx context.Context, id string, drainingSince, drainDeadline int64) ([]*store.SandboxRecord, error)
	SetCodeSandboxDrainingByName(ctx context.Context, tenantID, name string, drainingSince, drainDeadline int64) ([]*store.SandboxRecord, error)
}

// handleDeleteCodeSandbox handles DELETE /code/sandboxes/{id}. With no grace
// period, it deletes the sandbox, draining or not, and stops all its tasks.
// With a grace period, it makes the sandbox draining and answers 202.
func handleDeleteCodeSandbox(sandboxStore codeDeleteStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, drainer *CodeDrainer) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid sandbox id")
			return
		}
		obs.FieldsFrom(request.Context()).Add("sandbox_id", id)

		gracePeriod, ok := parseGracePeriodQuery(writer, request)
		if !ok {
			return
		}
		if gracePeriod > 0 {
			success = drainCodeSandbox(writer, request, sandboxStore, drainer, mrec, id, gracePeriod)
			return
		}

		deleted, err := deleteCodeSandbox(request.Context(), sandboxStore, reg, cfg, id, func(rec *store.SandboxRecord) bool {
			if !canAccessSandbox(request, rec) {
				return false
			}
			obs.FieldsFrom(request.Context()).Add("runner_id", rec.RunnerID)
			return true
		})
		if err != nil {
			writeInternalError(writer, request, codeDeleteFailureStatus(err), "failed to delete sandbox", err, "sandbox_id", id)
			return
		}
		if deleted == nil {
			// The same 404 for missing and inaccessible sandboxes, so a
			// tenant cannot find the sandboxes of other tenants.
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}
		observeDrainEndedByOtherDelete(mrec, deleted)
		writer.WriteHeader(http.StatusNoContent)
		success = true
	}
}

// drainCodeSandbox makes the code sandbox id draining for gracePeriod, starts
// its drain job and answers 202. It does not wait for its tasks. A sandbox
// that is already draining keeps its drain deadline and gets no new job. The
// answer is 404 for a sandbox that does not exist or that the caller cannot
// access. It reports whether it answered 202.
func drainCodeSandbox(writer http.ResponseWriter, request *http.Request, sandboxStore codeDeleteStore, drainer *CodeDrainer, mrec *metrics.APIRecorder, id string, gracePeriod time.Duration) bool {
	rec, err := sandboxStore.GetCodeSandbox(id)
	if err != nil {
		slog.ErrorContext(request.Context(), "read code sandbox failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to read the sandbox")
		return false
	}
	if rec == nil || !canAccessSandbox(request, rec) {
		// The same 404 for missing and inaccessible sandboxes, so a
		// tenant cannot find the sandboxes of other tenants.
		writeError(writer, http.StatusNotFound, "sandbox not found")
		return false
	}
	madeDraining, err := makeSandboxDraining(request.Context(), sandboxStore, id, gracePeriod)
	if err != nil {
		slog.ErrorContext(request.Context(), "drain code sandbox failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to drain the sandbox")
		return false
	}
	mrec.ObserveCodeDrainsStarted(len(madeDraining))
	startDrainJobs(drainer, madeDraining)
	writer.WriteHeader(http.StatusAccepted)
	return true
}

// makeSandboxDraining makes the code sandbox id draining from now, with the
// drain deadline of gracePeriod. It returns the sandboxes that it made
// draining: that sandbox, or none when it is already draining or no longer
// exists. It goes on when ctx is cancelled, because a sandbox that it makes
// draining and does not return gets no drain job. It stops after
// codeDrainStoreTimeout.
func makeSandboxDraining(ctx context.Context, sandboxStore codeDeleteStore, id string, gracePeriod time.Duration) ([]*store.SandboxRecord, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codeDrainStoreTimeout)
	defer cancel()
	now := time.Now()
	return sandboxStore.SetCodeSandboxDraining(ctx, id, now.Unix(), drainDeadline(now, gracePeriod))
}

// handleDeleteCodeSandboxByName handles DELETE /code/sandboxes/names/{name}.
// With no grace period, it deletes all code sandboxes of the caller's tenant
// that have the name, draining ones too, and stops all their tasks. It tries
// each sandbox even when one fails, so a retry has less left to do. With a
// grace period, it makes the sandbox that holds the name draining and answers
// 202.
func handleDeleteCodeSandboxByName(sandboxStore codeDeleteStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, drainer *CodeDrainer) http.HandlerFunc {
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

		gracePeriod, ok := parseGracePeriodQuery(writer, request)
		if !ok {
			return
		}
		if gracePeriod > 0 {
			success = drainCodeSandboxByName(writer, request, sandboxStore, drainer, mrec, tenantID, name, gracePeriod)
			return
		}

		recs, err := sandboxStore.ListCodeSandboxesByName(tenantID, name)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to list the sandboxes of the name", err)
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
			if deleted != nil {
				deletedIDs = append(deletedIDs, found.ID)
				observeDrainEndedByOtherDelete(mrec, deleted)
			}
		}
		obs.FieldsFrom(request.Context()).Add("sandbox_ids", deletedIDs)
		if firstErr != nil {
			// The log has each failed delete.
			writeError(writer, codeDeleteFailureStatus(firstErr), "failed to delete sandbox")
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

// drainCodeSandboxByName makes the code sandbox of the tenant that holds the
// name draining for gracePeriod, starts its drain job and answers 202. It
// does not wait for its tasks. A sandbox of the name that is already draining
// keeps its drain deadline and gets no new job. The answer is 404 when the
// tenant has no code sandbox with the name, draining or not. It reports
// whether it answered 202.
func drainCodeSandboxByName(writer http.ResponseWriter, request *http.Request, sandboxStore codeDeleteStore, drainer *CodeDrainer, mrec *metrics.APIRecorder, tenantID, name string, gracePeriod time.Duration) bool {
	recs, err := sandboxStore.ListCodeSandboxesByName(tenantID, name)
	if err != nil {
		slog.ErrorContext(request.Context(), "list code sandboxes of the name failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to list the sandboxes of the name")
		return false
	}
	if len(recs) == 0 {
		writeError(writer, http.StatusNotFound, "sandbox not found")
		return false
	}
	madeDraining, err := makeNameDraining(request.Context(), sandboxStore, tenantID, name, gracePeriod)
	if err != nil {
		slog.ErrorContext(request.Context(), "drain code sandbox by name failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to drain the sandbox")
		return false
	}
	obs.FieldsFrom(request.Context()).Add("sandbox_ids", sandboxIDs(madeDraining))
	mrec.ObserveCodeDrainsStarted(len(madeDraining))
	startDrainJobs(drainer, madeDraining)
	writer.WriteHeader(http.StatusAccepted)
	return true
}

// makeNameDraining makes the code sandbox of the tenant that holds the name
// draining from now, with the drain deadline of gracePeriod. It returns the
// sandboxes that it made draining: that sandbox, or none when no sandbox
// holds the name. It goes on when ctx is cancelled, because a sandbox that it
// makes draining and does not return gets no drain job. It stops after
// codeDrainStoreTimeout.
func makeNameDraining(ctx context.Context, sandboxStore codeDeleteStore, tenantID, name string, gracePeriod time.Duration) ([]*store.SandboxRecord, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codeDrainStoreTimeout)
	defer cancel()
	now := time.Now()
	return sandboxStore.SetCodeSandboxDrainingByName(ctx, tenantID, name, now.Unix(), drainDeadline(now, gracePeriod))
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

// codeDeleteFailureStatus is the status of a failed delete of a code sandbox:
// 502 when its runner did not delete it, or else 500.
func codeDeleteFailureStatus(err error) int {
	if _, ok := errors.AsType[*codeRunnerDeleteError](err); ok {
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}

// codeRunnerDeleteError is a failed delete of a code sandbox on its runner.
type codeRunnerDeleteError struct{ err error }

func (e *codeRunnerDeleteError) Error() string { return "runner delete: " + e.err.Error() }

func (e *codeRunnerDeleteError) Unwrap() error { return e.err }

// deleteCodeSandbox locks the code sandbox id and reads its record again.
// When the record exists and shouldDelete returns true for it, it deletes the
// sandbox on its runner, which stops all its tasks, and then deletes the
// record. It returns the record of the sandbox that it deleted, or nil. Once
// the delete starts, it goes on without ctx's cancellation, so a caller that
// goes away does not leave the sandbox half deleted. ctx's deadline still
// applies.
func deleteCodeSandbox(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, id string, shouldDelete func(*store.SandboxRecord) bool) (*store.SandboxRecord, error) {
	unlock, err := sandboxStore.LockSandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec, err := sandboxStore.GetCodeSandbox(id)
	if err != nil {
		return nil, err
	}
	if rec == nil || !shouldDelete(rec) {
		return nil, nil
	}
	deadline := time.Now().Add(runnerLifecycleBudget)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	deleteCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	if err := runnerctl.DeleteSandbox(deleteCtx, resolveControlAddr(rec, reg), cfg.RunnerAPIKey, runnerControlTLS(cfg), rec.ID); err != nil {
		return nil, &codeRunnerDeleteError{err: err}
	}
	if err := sandboxStore.Delete(rec.ID); err != nil {
		return nil, err
	}
	return rec, nil
}

// observeDrainEndedByOtherDelete records the drain of rec with the result
// other, if rec was draining. rec is the sandbox that a delete that is not
// part of its drain removed under the sandbox lock, or nil if it removed none.
func observeDrainEndedByOtherDelete(mrec *metrics.APIRecorder, rec *store.SandboxRecord) {
	if rec != nil && rec.IsDraining() {
		mrec.ObserveCodeDrainEnded(metrics.CodeDrainResultOther)
	}
}

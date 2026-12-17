// This file serves the route that deletes the code sandboxes of a group.

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

// codeDrainStoreTimeout is the longest time that a delete with a grace period
// waits for the store. A var so tests can shrink it.
var codeDrainStoreTimeout = 10 * time.Second

// codeGroupStore is the store of the group delete route.
type codeGroupStore interface {
	codeSandboxStore
	ListCodeSandboxesByGroup(tenantID, group string) ([]*store.SandboxRecord, error)
	SetCodeSandboxGroupsDraining(ctx context.Context, tenantID string, groups []string, drainingSince, drainDeadline int64) ([]*store.SandboxRecord, error)
}

// WithCodeDrainer gives the router the drainer of the code sandboxes that a
// delete with a grace period makes draining. Without it, or with nil, the
// drain timeout sweep deletes each of them at its drain deadline.
func WithCodeDrainer(drainer *CodeDrainer) RouterOption {
	return func(options *routerOptions) { options.codeDrainer = drainer }
}

// handleDeleteCodeSandboxGroup handles DELETE /code/sandbox-groups/{group}.
// With no grace period, it deletes the code sandboxes of the caller's tenant
// that have the group and answers 204. With a grace period, it makes them
// draining and answers 202. A group with no sandbox is not an error.
func handleDeleteCodeSandboxGroup(sandboxStore codeGroupStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, drainer *CodeDrainer) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		tenantID, ok := requireCodeSandboxTenant(writer, request)
		if !ok {
			return
		}
		group := request.PathValue("group")
		if !isValidCodeGroup(group) {
			writeError(writer, http.StatusBadRequest, "invalid group")
			return
		}
		gracePeriod, ok := parseGracePeriodQuery(writer, request)
		if !ok {
			return
		}
		if gracePeriod > 0 {
			success = drainCodeSandboxGroup(writer, request, sandboxStore, drainer, mrec, tenantID, group, gracePeriod)
		} else {
			success = deleteCodeSandboxGroup(writer, request, sandboxStore, reg, cfg, mrec, tenantID, group)
		}
	}
}

// drainCodeSandboxGroup makes the code sandboxes of the tenant that have the
// group draining for gracePeriod, starts their drain jobs and answers 202. It
// does not wait for their tasks. It reports whether it answered 202.
func drainCodeSandboxGroup(writer http.ResponseWriter, request *http.Request, sandboxStore codeGroupStore, drainer *CodeDrainer, mrec *metrics.APIRecorder, tenantID, group string, gracePeriod time.Duration) bool {
	records, err := makeGroupDraining(request.Context(), sandboxStore, tenantID, group, gracePeriod)
	if err != nil {
		slog.ErrorContext(request.Context(), "drain code sandbox group failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to drain the sandboxes")
		return false
	}
	obs.FieldsFrom(request.Context()).Add("sandbox_ids", sandboxIDs(records))
	mrec.ObserveCodeDrainsStarted(len(records))
	startDrainJobs(drainer, records)
	writer.WriteHeader(http.StatusAccepted)
	return true
}

// makeGroupDraining makes the code sandboxes of the tenant that have the
// group draining from now, with the drain deadline of gracePeriod, and
// returns them. It goes on when ctx is cancelled, because a sandbox that it
// makes draining and does not return gets no drain job. It stops after
// codeDrainStoreTimeout.
func makeGroupDraining(ctx context.Context, sandboxStore codeGroupStore, tenantID, group string, gracePeriod time.Duration) ([]*store.SandboxRecord, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codeDrainStoreTimeout)
	defer cancel()
	now := time.Now()
	return sandboxStore.SetCodeSandboxGroupsDraining(ctx, tenantID, []string{group}, now.Unix(), drainDeadline(now, gracePeriod))
}

// startDrainJobs gives records to drainer. Without a drainer no job starts,
// and the drain timeout sweep deletes each sandbox at its drain deadline.
func startDrainJobs(drainer *CodeDrainer, records []*store.SandboxRecord) {
	if drainer != nil {
		drainer.Drain(records)
	}
}

// sandboxIDs returns the id of each of records.
func sandboxIDs(records []*store.SandboxRecord) []string {
	ids := make([]string, len(records))
	for index, rec := range records {
		ids[index] = rec.ID
	}
	return ids
}

// deleteCodeSandboxGroup deletes the code sandboxes of the tenant that have
// the group, draining ones too, stops all their tasks and answers 204. It
// reports whether it answered 204.
func deleteCodeSandboxGroup(writer http.ResponseWriter, request *http.Request, sandboxStore codeGroupStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, tenantID, group string) bool {
	recs, err := sandboxStore.ListCodeSandboxesByGroup(tenantID, group)
	if err != nil {
		slog.ErrorContext(request.Context(), "list code sandboxes of the group failed", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to list the sandboxes of the group")
		return false
	}
	deletedIDs, err := deleteEachCodeSandbox(request.Context(), sandboxStore, reg, cfg, mrec, recs, func(rec *store.SandboxRecord) bool {
		return rec.TenantID == tenantID && rec.Group == group
	})
	obs.FieldsFrom(request.Context()).Add("sandbox_ids", deletedIDs)
	if err != nil {
		writeCodeGroupDeleteError(writer, err)
		return false
	}
	writer.WriteHeader(http.StatusNoContent)
	return true
}

// writeCodeGroupDeleteError answers a failed delete of the sandboxes of a
// group with a fixed message: 502 when a runner did not delete a sandbox, or
// else 500. The log has the failure of each sandbox.
func writeCodeGroupDeleteError(writer http.ResponseWriter, err error) {
	var runnerErr *codeRunnerDeleteError
	if errors.As(err, &runnerErr) {
		writeError(writer, http.StatusBadGateway, "a runner did not delete one or more sandboxes")
		return
	}
	writeError(writer, http.StatusInternalServerError, "failed to delete the sandboxes of the group")
}

// deleteEachCodeSandbox deletes each of recs that shouldDelete accepts when
// its record is read again under the sandbox lock. It tries each sandbox even
// when one fails, so a retry has less left to do. It returns the ids of the
// sandboxes that it deleted, and the first failure.
func deleteEachCodeSandbox(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, recs []*store.SandboxRecord, shouldDelete func(*store.SandboxRecord) bool) (deletedIDs []string, firstErr error) {
	for _, found := range recs {
		if err := ctx.Err(); err != nil {
			// The client has gone. The deletes that started are done. Do
			// not report success, because sandboxes can remain.
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		deleted, err := deleteCodeSandbox(ctx, sandboxStore, reg, cfg, found.ID, shouldDelete)
		if err != nil {
			slog.ErrorContext(ctx, "delete code sandbox failed",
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
	return deletedIDs, firstErr
}

// This file serves the route that drains the code sandboxes of groups.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

// maxCodeDrainGroups is the largest number of groups in a drain request.
const maxCodeDrainGroups = 100

// maxCodeDrainBody bounds the drain request body. A body with
// maxCodeDrainGroups groups of the largest size has about 13 KiB.
const maxCodeDrainBody = 16 << 10 // 16 KiB

// codeDrainStoreTimeout is the longest time that a drain request waits for
// the store. A var so tests can shrink it.
var codeDrainStoreTimeout = 10 * time.Second

var errInvalidCodeDrainGroupCount = fmt.Errorf("invalid groups: 1 to %d groups", maxCodeDrainGroups)

// codeDrainStore is the store of the drain route.
type codeDrainStore interface {
	SetCodeSandboxGroupsDraining(ctx context.Context, tenantID string, groups []string, drainingSince int64) ([]*store.SandboxRecord, error)
}

// WithCodeDrainer serves the drain route of code sandboxes with drainer.
// Without it, or with nil, the router has no drain route.
func WithCodeDrainer(drainer *CodeDrainer) RouterOption {
	return func(options *routerOptions) { options.codeDrainer = drainer }
}

type drainCodeSandboxGroupsRequest struct {
	Groups []string `json:"groups"`
}

// validate refuses a request with no group, with more than maxCodeDrainGroups
// groups or with a group that is not valid.
func (req *drainCodeSandboxGroupsRequest) validate() error {
	switch {
	case len(req.Groups) < 1 || len(req.Groups) > maxCodeDrainGroups:
		return errInvalidCodeDrainGroupCount
	case !allValidCodeGroups(req.Groups):
		return errInvalidCodeGroup
	}
	return nil
}

// allValidCodeGroups reports whether each of groups can group code sandboxes.
func allValidCodeGroups(groups []string) bool {
	return !slices.ContainsFunc(groups, func(group string) bool { return !isValidCodeGroup(group) })
}

// handleDrainCodeSandboxGroups handles POST /code/sandbox-drains. It makes
// the code sandboxes of the caller's tenant that have one of the groups
// draining, gives them to drainer and answers 202. It does not wait for the
// drains.
func handleDrainCodeSandboxGroups(sandboxStore codeDrainStore, drainer *CodeDrainer, mrec *metrics.APIRecorder) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		tenantID, ok := requireCodeSandboxTenant(writer, request)
		if !ok {
			return
		}
		groups, ok := readCodeDrainGroups(writer, request)
		if !ok {
			return
		}
		records, err := makeGroupsDraining(request.Context(), sandboxStore, tenantID, groups)
		if err != nil {
			slog.ErrorContext(request.Context(), "drain code sandbox groups failed", "error", err)
			writeError(writer, http.StatusInternalServerError, "failed to drain the sandboxes")
			return
		}
		obs.FieldsFrom(request.Context()).Add("sandbox_ids", sandboxIDs(records))
		mrec.ObserveCodeDrainsStarted(len(records))
		drainer.Drain(records)
		writer.WriteHeader(http.StatusAccepted)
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

// readCodeDrainGroups returns the groups of the drain request. It answers
// 400 for a body that is not a valid drain request. Then ok is false.
func readCodeDrainGroups(writer http.ResponseWriter, request *http.Request) (groups []string, ok bool) {
	var drainRequest drainCodeSandboxGroupsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, maxCodeDrainBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&drainRequest); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return nil, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return nil, false
	}
	if err := drainRequest.validate(); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return nil, false
	}
	return drainRequest.Groups, true
}

// makeGroupsDraining makes the code sandboxes of the tenant that have one of
// groups draining from now, and returns them. It goes on when ctx is
// cancelled, because a sandbox that it makes draining and does not return
// gets no drain. It stops after codeDrainStoreTimeout.
func makeGroupsDraining(ctx context.Context, sandboxStore codeDrainStore, tenantID string, groups []string) ([]*store.SandboxRecord, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codeDrainStoreTimeout)
	defer cancel()
	return sandboxStore.SetCodeSandboxGroupsDraining(ctx, tenantID, groups, time.Now().Unix())
}

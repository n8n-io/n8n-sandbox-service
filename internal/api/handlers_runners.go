// Serve the routes for admin and scaler keys that list the runners and that
// cordon or uncordon a runner.

package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

const runnerCordonTimeout = 10 * time.Second

type runnerResponse struct {
	ID       string `json:"id"`
	Healthy  bool   `json:"healthy"`
	Cordoned bool   `json:"cordoned"`
	// Empty and 0 unless cordoned and the owner is known.
	CordonedBy      string `json:"cordoned_by"`
	CordonedAt      int64  `json:"cordoned_at"`
	CapacityTotal   int32  `json:"capacity_total"`
	CapacityUsed    int32  `json:"capacity_used"`
	CapacityStopped int32  `json:"capacity_stopped"`
	LastSeen        int64  `json:"last_seen"`
}

type listRunnersResponse struct {
	Runners []runnerResponse `json:"runners"`
}

func handleListRunners(reg registry.RunnerRegistry) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdminOrScaler(writer, request) {
			return
		}
		runners, err := reg.List()
		if err != nil {
			slog.ErrorContext(request.Context(), "list runners", "error", err)
			writeError(writer, http.StatusInternalServerError, "failed to list runners")
			return
		}
		out := listRunnersResponse{Runners: make([]runnerResponse, 0, len(runners))}
		for _, run := range runners {
			resp := runnerResponse{
				ID:              run.ID,
				Healthy:         run.Healthy,
				Cordoned:        run.Cordoned,
				CapacityTotal:   run.CapacityTotal,
				CapacityUsed:    run.CapacityUsed,
				CapacityStopped: run.CapacityStopped,
				LastSeen:        run.LastSeen.Unix(),
			}
			// An owner without a cordon is one the runner hasn't reported yet,
			// or no longer has.
			if run.Cordoned && run.CordonedBy != "" {
				resp.CordonedBy, resp.CordonedAt = run.CordonedBy, run.CordonedAt.Unix()
			}
			out.Runners = append(out.Runners, resp)
		}
		writeJSON(writer, http.StatusOK, out)
	}
}

type runnerCordonResponse struct {
	ID         string `json:"id"`
	Cordoned   bool   `json:"cordoned"`
	CordonedBy string `json:"cordoned_by"`
}

type runnerCordonAction int

const (
	cordonRunner runnerCordonAction = iota
	uncordonRunner
)

// handleSetRunnerCordon serves PUT (cordoned) and DELETE (not cordoned)
// /admin/runners/{id}/cordon. The runner holds the state; the registry learns
// it from the heartbeat the runner sends on the change. The cordon's owner is
// the caller's role: an admin takes any cordon over, a scaler only changes its
// own.
func handleSetRunnerCordon(reg registry.RunnerRegistry, cfg *config.APIConfig, action runnerCordonAction) http.HandlerFunc {
	cordoned := action == cordonRunner
	return func(writer http.ResponseWriter, request *http.Request) {
		if !requireAdminOrScaler(writer, request) {
			return
		}
		caller, _ := authFromContext(request.Context())
		owner := string(caller.Role)
		claimant := registry.CordonClaimant{Name: owner, MayTakeOver: caller.Role == roleAdmin}
		id := request.PathValue("id")
		run, ok := reg.Get(id)
		if !ok {
			writeError(writer, http.StatusNotFound, "runner not found")
			return
		}
		fields := obs.FieldsFrom(request.Context())
		fields.Add("runner_id", id)
		fields.Add("auth_role", owner)
		// The Postgres registry keeps rows for runners that are long gone.
		if time.Since(run.LastSeen) > cfg.HeartbeatGrace {
			writeError(writer, http.StatusServiceUnavailable, "runner unavailable")
			return
		}

		// The owner is recorded before the runner is asked, so checking and
		// claiming it is one step. If the runner then doesn't apply the
		// cordon, its heartbeats clear the owner within about 30 s, unless
		// the runner is cordoned already: then the new owner stays.
		if cordoned {
			claimed, err := reg.ClaimCordon(id, claimant)
			if err != nil {
				slog.ErrorContext(request.Context(), "claim runner cordon", "runner_id", id, "error", err)
				writeError(writer, http.StatusInternalServerError, "failed to record the cordon owner")
				return
			}
			if !claimed {
				writeError(writer, http.StatusConflict, "runner cordoned by someone else")
				return
			}
		} else if caller.Role != roleAdmin && cordonHeldByOther(run, owner) {
			writeError(writer, http.StatusConflict, "runner cordoned by someone else")
			return
		}

		ctx, cancel := context.WithTimeout(request.Context(), runnerCordonTimeout)
		defer cancel()
		got, err := runnerctl.SetCordon(ctx, run.ControlGRPCAddr, cfg.RunnerAPIKey, runnerControlTLS(cfg), id, cordoned)
		if err != nil {
			slog.WarnContext(request.Context(), "set runner cordon", "runner_id", id, "cordoned", cordoned, "error", err)
			switch status.Code(err) {
			case codes.Unavailable, codes.DeadlineExceeded:
				writeError(writer, http.StatusServiceUnavailable, "runner unavailable")
			case codes.FailedPrecondition:
				writeError(writer, http.StatusConflict, "another runner now has this runner's address")
			default:
				writeError(writer, http.StatusBadGateway, "runner did not apply the cordon")
			}
			return
		}
		if !cordoned {
			released, err := reg.ReleaseCordon(id, claimant)
			switch {
			case err != nil:
				// The heartbeats that report the uncordon clear the owner too.
				slog.WarnContext(request.Context(), "release runner cordon", "runner_id", id, "error", err)
			case !released:
				// An admin took the cordon over after the check above, and the
				// uncordon may have undone theirs. The client may have given up on
				// this request by now, and ctx may be spent, so cordon it again
				// on a context of its own.
				slog.WarnContext(request.Context(), "runner cordon taken over during an uncordon, cordoning it again", "runner_id", id)
				againCtx, cancelAgain := context.WithTimeout(context.WithoutCancel(request.Context()), runnerCordonTimeout)
				defer cancelAgain()
				if _, err := runnerctl.SetCordon(againCtx, run.ControlGRPCAddr, cfg.RunnerAPIKey, runnerControlTLS(cfg), id, true); err != nil {
					slog.ErrorContext(request.Context(), "cordon runner again", "runner_id", id, "error", err)
				}
				writeError(writer, http.StatusConflict, "runner cordoned by someone else")
				return
			}
		}
		fields.Add("cordoned", got)
		resp := runnerCordonResponse{ID: id, Cordoned: got}
		if got {
			resp.CordonedBy = owner
		}
		writeJSON(writer, http.StatusOK, resp)
	}
}

// cordonHeldByOther reports whether the runner's cordon, or the claim on it,
// belongs to someone other than owner. A cordon whose owner is unknown does.
func cordonHeldByOther(run *registry.Runner, owner string) bool {
	if run.CordonedBy == "" {
		return run.Cordoned
	}
	return run.CordonedBy != owner
}

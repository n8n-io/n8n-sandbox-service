// Hold the create route of code sandboxes. Validate the request, make
// concurrent creates of the same tenant and name on one pod run one at a time,
// get the runtime volume and place the sandbox on a runner.

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// codeSandboxStore is the store of the code sandbox routes.
type codeSandboxStore interface {
	Create(record *store.SandboxRecord) error
	GetCodeSandbox(id string) (*store.SandboxRecord, error)
	GetCodeSandboxByName(tenantID, name string) (*store.SandboxRecord, error)
	ListCodeSandboxesByName(tenantID, name string) ([]*store.SandboxRecord, error)
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// reasonSettingsMismatch marks a 409 for a create whose name already points to
// a code sandbox created with other settings.
const reasonSettingsMismatch = "sandbox_settings_mismatch"

// reasonRuntimeVolumePrefix starts the reason of a create that cannot have its
// runtime volume. A volumes.LeftOut value follows it.
const reasonRuntimeVolumePrefix = "runtime_volume_"

// Code sandbox runtimes.
const (
	codeRuntimeJS     = "n8n-js"
	codeRuntimePython = "n8n-python"
)

// maxCodeCreateBody bounds the create request body.
const maxCodeCreateBody = 4096

// runtimeVolumeLookupTimeout bounds the search for the runtime volume and its
// read URL. Both take milliseconds. The create has no deadline of its own.
const runtimeVolumeLookupTimeout = 15 * time.Second

var (
	codeNameRegex = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	// The last character is the last one of the runtime volume name, which
	// must be a letter or a digit.
	codeRuntimeVersionRegex = regexp.MustCompile(`^[A-Za-z0-9.+-]{0,63}[A-Za-z0-9]$`)
)

type createCodeSandboxRequest struct {
	Name           string `json:"name"`
	Group          string `json:"group"`
	Runtime        string `json:"runtime"`
	RuntimeVersion string `json:"runtimeVersion"`
	MaxConcurrency int    `json:"maxConcurrency"`
	MemoryMb       int    `json:"memoryMb"`
	IdleTimeoutMs  int64  `json:"idleTimeoutMs"`
	MaxAgeMs       int64  `json:"maxAgeMs"`
}

// isValidCodeName reports whether name can name a code sandbox. A name of only
// dots is refused: in a URL path, "." and ".." do not reach the name routes.
func isValidCodeName(name string) bool {
	return codeNameRegex.MatchString(name) && strings.Trim(name, ".") != ""
}

// isValidCodeGroup reports whether group can group code sandboxes. A group
// follows the rule of a name.
func isValidCodeGroup(group string) bool {
	return isValidCodeName(group)
}

// hasGroup reports whether req puts the sandbox in a group.
func (req *createCodeSandboxRequest) hasGroup() bool {
	return req.Group != ""
}

func (req *createCodeSandboxRequest) validate() error {
	switch {
	case !isValidCodeName(req.Name):
		return errors.New("invalid name: 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' and '-', not only dots")
	case req.hasGroup() && !isValidCodeGroup(req.Group):
		return errors.New("invalid group: 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' and '-', not only dots")
	case req.Runtime != codeRuntimeJS && req.Runtime != codeRuntimePython:
		return fmt.Errorf("invalid runtime: must be %q or %q", codeRuntimeJS, codeRuntimePython)
	case !codeRuntimeVersionRegex.MatchString(req.RuntimeVersion):
		return errors.New("invalid runtimeVersion")
	case req.MaxConcurrency <= 0:
		return errors.New("invalid maxConcurrency: must be greater than 0")
	case req.MemoryMb < codetask.MinSandboxMemoryMB:
		return fmt.Errorf("invalid memoryMb: must be at least %d", codetask.MinSandboxMemoryMB)
	case req.IdleTimeoutMs < 0:
		return errors.New("invalid idleTimeoutMs: must not be negative")
	case req.MaxAgeMs < 0:
		return errors.New("invalid maxAgeMs: must not be negative")
	}
	return nil
}

// checkMaximums refuses a limit of req above the largest one cfg allows for a
// new sandbox.
func (req *createCodeSandboxRequest) checkMaximums(cfg *config.APIConfig) error {
	switch {
	case req.MaxConcurrency > cfg.CodeMaxConcurrency:
		return fmt.Errorf("invalid maxConcurrency: must be at most %d", cfg.CodeMaxConcurrency)
	case req.MemoryMb > cfg.CodeMaxMemoryMB:
		return fmt.Errorf("invalid memoryMb: must be at most %d", cfg.CodeMaxMemoryMB)
	case req.IdleTimeoutMs > cfg.CodeMaxIdleTimeout.Milliseconds():
		return fmt.Errorf("invalid idleTimeoutMs: must be at most %d", cfg.CodeMaxIdleTimeout.Milliseconds())
	}
	return nil
}

// codeSandboxSettings are the request fields a code sandbox is created with,
// all but the name and the group. Creates of one name get the current sandbox
// only when these are equal. The group is left out so that a client that
// starts to send groups still gets the sandboxes it created without one.
type codeSandboxSettings struct {
	Runtime        string `json:"runtime"`
	RuntimeVersion string `json:"runtimeVersion"`
	MaxConcurrency int    `json:"maxConcurrency"`
	MemoryMb       int    `json:"memoryMb"`
	IdleTimeoutMs  int64  `json:"idleTimeoutMs"`
	MaxAgeMs       int64  `json:"maxAgeMs"`
}

// optionsHash is the hex SHA-256 of the JSON of req's codeSandboxSettings.
func (req *createCodeSandboxRequest) optionsHash() string {
	// Marshalling a struct of strings and ints cannot fail.
	encoded, _ := json.Marshal(codeSandboxSettings{
		Runtime:        req.Runtime,
		RuntimeVersion: req.RuntimeVersion,
		MaxConcurrency: req.MaxConcurrency,
		MemoryMb:       req.MemoryMb,
		IdleTimeoutMs:  req.IdleTimeoutMs,
		MaxAgeMs:       req.MaxAgeMs,
	})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// runtimeVolume is the request for the runtime volume of req, a required one.
func (req *createCodeSandboxRequest) runtimeVolume() volumes.CreateVolumeRequest {
	return volumes.CreateVolumeRequest{
		Name:      codetask.RuntimeVolumeName(req.Runtime, req.RuntimeVersion),
		MountPath: codetask.RuntimeMountPath,
	}
}

// codeSandboxLimits are the limits a code sandbox runs with. IdleTimeoutMs 0
// means no idle timeout.
type codeSandboxLimits struct {
	MaxConcurrency int   `json:"maxConcurrency"`
	MemoryMb       int   `json:"memoryMb"`
	IdleTimeoutMs  int64 `json:"idleTimeoutMs"`
}

// appliedLimits returns the limits a sandbox with req's settings runs with.
// The daemon still uses its default lanes.
func (req *createCodeSandboxRequest) appliedLimits(cfg *config.APIConfig) codeSandboxLimits {
	return codeSandboxLimits{
		MaxConcurrency: codetask.DefaultSandboxConcurrency,
		MemoryMb:       req.MemoryMb,
		IdleTimeoutMs:  codeIdleWindow(cfg, req.IdleTimeoutMs).Milliseconds(),
	}
}

type codeSandboxResponse struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Created bool              `json:"created"`
	State   string            `json:"state"`
	Limits  codeSandboxLimits `json:"limits"`
}

// codeCreateError is a create failure with the response it gets.
type codeCreateError struct {
	code       int
	msg        string
	reason     string
	retryAfter string
}

func (e *codeCreateError) Error() string { return e.msg }

func writeCodeCreateError(writer http.ResponseWriter, request *http.Request, err error) {
	var cerr *codeCreateError
	switch {
	case errors.As(err, &cerr):
		if cerr.retryAfter != "" {
			writer.Header().Set("Retry-After", cerr.retryAfter)
		}
		writeErrorReason(writer, cerr.code, cerr.msg, cerr.reason)
	case errors.Is(err, registry.ErrNoRunners), errors.Is(err, errRunnersAtCapacity):
		writeNoCapacity(writer, err)
	default:
		writeInternalError(writer, request, http.StatusInternalServerError, "failed to create sandbox", err)
	}
}

// codeCreateResult is what the creates of one name share.
type codeCreateResult struct {
	rec     *store.SandboxRecord
	created bool
}

// codeCreateOutcome is how one create ended, with the hash of its settings.
type codeCreateOutcome struct {
	hash string
	res  *codeCreateResult
	err  error
}

// createInTurn runs create, which has the settings of hash, when no other
// create of key is in progress on this pod. Otherwise it returns the outcome
// of that one, except its failure when its settings are other ones: that
// failure can come from those settings, so createInTurn takes a new turn. ran
// tells whether the result is from this call's create. It fails when ctx ends
// between two turns.
func createInTurn(ctx context.Context, flight *singleflight.Group, key, hash string, create func() (*codeCreateResult, error)) (*codeCreateResult, bool, error) {
	for {
		ran := false
		// The error is in the outcome, so that a failure comes with its hash.
		result, _, _ := flight.Do(key, func() (any, error) {
			ran = true
			res, err := create()
			return &codeCreateOutcome{hash: hash, res: res, err: err}, nil
		})
		outcome := result.(*codeCreateOutcome)
		if outcome.err == nil || outcome.hash == hash {
			return outcome.res, ran, outcome.err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
}

// handleCreateCodeSandbox handles POST /code/sandboxes: it returns the
// current code sandbox of the name, or creates one. Concurrent creates of a
// name on this pod run one at a time through flight; across pods the store's
// unique name index decides, and a create that loses deletes its runner
// sandbox and returns the one that was saved.
func handleCreateCodeSandbox(sandboxStore codeSandboxStore, tenants tenantGetter, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, quota *tenantQuota, flight *singleflight.Group, attacher *volumes.Attacher) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpCreate, success) }()

		authID, ok := authFromContext(request.Context())
		if !ok {
			writeError(writer, http.StatusUnauthorized, "invalid API key")
			return
		}
		// Before any work: the tenant resolution below defaults to the admin
		// pseudo-tenant, which must never apply to a role other than admin.
		if authID.Role != roleAdmin && authID.Role != roleTenant {
			writeError(writer, http.StatusForbidden, "sandbox access requires an admin or tenant API key")
			return
		}

		var req createCodeSandboxRequest
		decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, maxCodeCreateBody))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeError(writer, http.StatusBadRequest, "invalid request body")
			return
		}
		setCodeScope(writer, req.Group)
		if err := req.validate(); err != nil {
			writeError(writer, http.StatusBadRequest, err.Error())
			return
		}

		// Admin keys share the admin pseudo-tenant, which has no quota.
		owner := codeSandboxOwner{tenantID: store.AdminTenantID}
		if authID.Role == roleTenant {
			tenant, err := tenants.GetTenant(authID.TenantID)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err)
				return
			}
			if tenant == nil {
				writeError(writer, http.StatusUnauthorized, "invalid API key")
				return
			}
			owner = codeSandboxOwner{tenantID: tenant.ID, maxSandboxes: tenant.MaxSandboxes}
		}
		tenantID := owner.tenantID

		hash := req.optionsHash()
		// The shared create goes on when this client leaves: the others
		// waiting for it must not fail with it, and a runner create in
		// progress finishes anyway (see runnerCreateBudget).
		shared := request.WithContext(context.WithoutCancel(request.Context()))
		res, ran, err := createInTurn(request.Context(), flight, tenantID+"\x00"+req.Name, hash, func() (*codeCreateResult, error) {
			return createCodeSandbox(shared, sandboxStore, reg, cfg, mrec, quota, attacher, owner, &req, hash)
		})
		if err != nil {
			writeCodeCreateError(writer, request, err)
			return
		}
		// A reused sandbox keeps its original group.
		setCodeScope(writer, res.rec.Group)
		obs.FieldsFrom(request.Context()).Add("sandbox_id", res.rec.ID)
		if res.rec.OptionsHash != hash {
			writeErrorReason(writer, http.StatusConflict, "sandbox name exists with other settings", reasonSettingsMismatch)
			return
		}
		code := http.StatusOK
		created := ran && res.created
		if created {
			code = http.StatusCreated
		}
		// The settings of the sandbox are those of req: their hashes are equal.
		writeJSON(writer, code, &codeSandboxResponse{ID: res.rec.ID, Name: res.rec.Name, Created: created, State: "ready", Limits: req.appliedLimits(cfg)})
		success = true
	}
}

// codePlacementError gives a create error from placeSandbox its response.
// All errors but the placement sentinels and the runner refusals get a
// generic message: they can hold runner details, such as the Docker command
// line or a dial target. placeSandbox has logged them.
func codePlacementError(err error) error {
	if errors.Is(err, registry.ErrNoRunners) || errors.Is(err, errRunnersAtCapacity) {
		return err
	}
	switch status.Code(err) {
	case codes.FailedPrecondition:
		return &codeCreateError{code: http.StatusBadGateway, msg: "runner does not support code sandboxes"}
	case codes.InvalidArgument:
		// The request is valid for the API, so the runner and the API do not
		// agree: the runner's maximum memory is below the API's, or the
		// runner is from before runtime volumes.
		return &codeCreateError{code: http.StatusBadGateway, msg: "runner refused the sandbox settings"}
	case codes.Unavailable:
		return &codeCreateError{code: http.StatusServiceUnavailable, msg: "runner not ready for code sandboxes, retry", retryAfter: "1"}
	}
	return &codeCreateError{code: http.StatusInternalServerError, msg: "failed to create sandbox"}
}

// codeRuntimeVolumeError gives a failure to prepare the runtime volume request
// its response.
func codeRuntimeVolumeError(ctx context.Context, err error, request volumes.CreateVolumeRequest) error {
	var requiredErr *volumes.RequiredError
	if !errors.As(err, &requiredErr) {
		slog.ErrorContext(ctx, "create code sandbox failed: find the runtime volume", "volume_name", request.Name, "error", err)
		return &codeCreateError{code: http.StatusInternalServerError, msg: "failed to find the runtime volume"}
	}
	unavailable := &codeCreateError{code: http.StatusUnprocessableEntity, reason: reasonRuntimeVolumePrefix + requiredErr.Reason}
	switch requiredErr.Reason {
	case volumes.LeftOutNotFound:
		unavailable.msg = "no runtime volume for this runtime and runtimeVersion: publish " + request.Name
	case volumes.LeftOutNoImage:
		unavailable.msg = "the runtime volume " + request.Name + " has no image for this service's runners: publish it again"
	case volumes.LeftOutTooLarge:
		unavailable.msg = "the runtime volume " + request.Name + " is too large for a runner"
	default:
		unavailable.code = http.StatusServiceUnavailable
		unavailable.msg = "the volume store could not hand the runtime volume to the runner, retry"
		unavailable.retryAfter = "1"
	}
	return unavailable
}

// codeSandboxOwner is the tenant a code sandbox is created for.
type codeSandboxOwner struct {
	tenantID     string
	maxSandboxes int // 0 = unlimited
}

// createCodeSandbox returns the current code sandbox of the name, or creates
// it with req's settings.
func createCodeSandbox(request *http.Request, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, quota *tenantQuota, attacher *volumes.Attacher, owner codeSandboxOwner, req *createCodeSandboxRequest, hash string) (*codeCreateResult, error) {
	ctx := request.Context()
	tenantID := owner.tenantID

	existing, err := sandboxStore.GetCodeSandboxByName(tenantID, req.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !isPastIdleDeleteWindow(existing, cfg, time.Now().Unix()) {
		return &codeCreateResult{rec: existing}, nil
	}
	// After the return of the current sandbox: a maximum lowered since its
	// create must not refuse it.
	if err := req.checkMaximums(cfg); err != nil {
		return nil, &codeCreateError{code: http.StatusBadRequest, msg: err.Error()}
	}
	if existing != nil {
		// Past its idle window the sandbox is as good as gone, and its name
		// would keep pointing to it until the sweeper ran.
		refreshed, err := deleteIdleCodeSandbox(ctx, sandboxStore, reg, cfg, mrec, existing)
		if err != nil {
			return nil, err
		}
		if refreshed != nil {
			return &codeCreateResult{rec: refreshed}, nil
		}
	}

	// Before the quota: a refused or slow lookup must not hold a slot.
	runtimeVolume := req.runtimeVolume()
	lookupCtx, cancelLookup := context.WithTimeout(ctx, runtimeVolumeLookupTimeout)
	attachment, err := attacher.Prepare(lookupCtx, []volumes.CreateVolumeRequest{runtimeVolume})
	cancelLookup()
	if err != nil {
		return nil, codeRuntimeVolumeError(ctx, err, runtimeVolume)
	}

	releaseQuota, ok, err := quota.reserve(tenantID, owner.maxSandboxes)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &codeCreateError{code: http.StatusForbidden, msg: "tenant sandbox quota exceeded"}
	}
	// A create that is not saved frees its slot on return, after any runner
	// rollback; a saved one right after the save, below.
	defer releaseQuota(false)

	sandboxID := generateUUID()
	requested := runnerruntime.CreateOptions{
		Egress:   runnerruntime.EgressNone,
		Volumes:  attachment.RunnerVolumes(),
		CodeOpts: &runnerruntime.CodeOptions{MemoryMB: int64(req.MemoryMb)},
	}
	createOptionsJSON, err := json.Marshal(requested)
	if err != nil {
		return nil, err
	}

	now := time.Now().Unix()
	createStart := time.Now()
	created := func(saved *store.SandboxRecord) *codeCreateResult {
		mrec.ObserveCodeCreate(store.CodeScopeType(saved.Group), time.Since(createStart))
		return &codeCreateResult{rec: saved, created: true}
	}
	placed, err := placeSandbox(request, reg, cfg, mrec, sandboxID, string(createOptionsJSON),
		"tenant_id", tenantID, "kind", sandboxkind.Code)
	if err != nil {
		return nil, codePlacementError(err)
	}
	run, gresp := placed.run, placed.resp
	controlAddr := run.ControlGRPCAddr
	rollbackRunnerCreate := func() {
		deleteCtx, cancelDelete := context.WithTimeout(ctx, runnerCreateBudget)
		delErr := runnerctl.DeleteSandbox(deleteCtx, controlAddr, cfg.RunnerAPIKey, runnerControlTLS(cfg), sandboxID)
		cancelDelete()
		if delErr != nil {
			slog.ErrorContext(ctx, "create code sandbox failed: compensating runner delete, sandbox is untracked",
				"sandbox_id", sandboxID, "runner_id", run.ID, "runner_control_grpc_addr", controlAddr, "error", delErr)
		}
	}

	// A runner from before code sandboxes ignores the code options and starts
	// a general sandbox, so its echo has no code.
	applied, err := parseAppliedCreateOptions(gresp.GetAppliedCreateOptionsJson())
	if err != nil || applied.Egress != requested.Egress {
		rollbackRunnerCreate()
		slog.ErrorContext(ctx, "create code sandbox failed: runner did not apply the requested egress",
			"sandbox_id", sandboxID, "runner_id", run.ID,
			"applied_create_options_json", gresp.GetAppliedCreateOptionsJson(), "error", err)
		return nil, &codeCreateError{code: http.StatusBadGateway, msg: "runner did not apply the requested egress"}
	}
	if applied.CodeOpts == nil || *applied.CodeOpts != *requested.CodeOpts {
		rollbackRunnerCreate()
		slog.ErrorContext(ctx, "create code sandbox failed: runner did not apply the code options",
			"sandbox_id", sandboxID, "runner_id", run.ID,
			"applied_create_options_json", gresp.GetAppliedCreateOptionsJson())
		return nil, &codeCreateError{code: http.StatusBadGateway, msg: "runner does not support code sandboxes"}
	}
	// A runner that ignores volumes echoes none.
	if err := attachment.Apply(applied.Volumes); err != nil {
		rollbackRunnerCreate()
		slog.ErrorContext(ctx, "create code sandbox failed: runner did not apply the runtime volume",
			"sandbox_id", sandboxID, "runner_id", run.ID, "volume_name", runtimeVolume.Name, "error", err)
		return nil, &codeCreateError{code: http.StatusBadGateway, msg: "runner did not apply the runtime volume"}
	}
	// Plain structs of strings and bools always encode.
	volumesJSON, _ := json.Marshal(attachment.Volumes)

	record := &store.SandboxRecord{
		ID:                    sandboxID,
		Status:                "running",
		CreatedAt:             now,
		LastActiveAt:          now,
		ContainerIP:           gresp.GetContainerIp(),
		DaemonPort:            8081,
		RunnerID:              run.ID,
		RunnerHTTPBase:        strings.TrimRight(run.HTTPBaseURL, "/"),
		RunnerControlGRPCAddr: controlAddr,
		TenantID:              tenantID,
		Ephemeral:             true,
		Egress:                string(runnerruntime.EgressNone),
		Kind:                  sandboxkind.Code,
		Volumes:               string(volumesJSON),
		Name:                  req.Name,
		Group:                 req.Group,
		OptionsHash:           hash,
		IdleTimeoutMs:         req.IdleTimeoutMs,
		MaxAgeMs:              req.MaxAgeMs,
	}
	err = sandboxStore.Create(record)
	if errors.Is(err, store.ErrSandboxNameTaken) {
		// Another API pod saved a sandbox for the name first.
		rollbackRunnerCreate()
		winner, getErr := sandboxStore.GetCodeSandboxByName(tenantID, req.Name)
		if getErr != nil {
			return nil, getErr
		}
		if winner == nil {
			return nil, &codeCreateError{code: http.StatusServiceUnavailable, msg: "sandbox name changed during create, retry", retryAfter: "1"}
		}
		return &codeCreateResult{rec: winner}, nil
	}
	if errors.Is(err, store.ErrTenantQuotaExceeded) || errors.Is(err, store.ErrTenantNotFound) {
		rollbackRunnerCreate()
		slog.ErrorContext(ctx, "create code sandbox failed: store refused record",
			"sandbox_id", sandboxID, "runner_id", run.ID, "error", err)
		if errors.Is(err, store.ErrTenantQuotaExceeded) {
			return nil, &codeCreateError{code: http.StatusForbidden, msg: "tenant sandbox quota exceeded"}
		}
		return nil, &codeCreateError{code: http.StatusConflict, msg: "tenant not found"}
	}
	if err != nil {
		// The row may have been saved anyway, say when a commit's reply was
		// lost. A saved row must keep its runner sandbox, or the name would
		// point to a sandbox that is gone.
		saved, getErr := sandboxStore.GetCodeSandbox(sandboxID)
		if getErr == nil && saved != nil {
			releaseQuota(true)
			slog.WarnContext(ctx, "create code sandbox: record saved despite store error",
				"sandbox_id", sandboxID, "runner_id", run.ID, "error", err)
			return created(saved), nil
		}
		rollbackRunnerCreate()
		if getErr != nil {
			// Unknown whether the row is saved: remove it if it is, and count
			// it as saved for the quota, the safe side.
			if delErr := sandboxStore.Delete(sandboxID); delErr != nil {
				slog.ErrorContext(ctx, "create code sandbox failed: removing a possibly saved record",
					"sandbox_id", sandboxID, "error", delErr)
			}
			releaseQuota(true)
		}
		slog.ErrorContext(ctx, "create code sandbox failed: store record",
			"sandbox_id", sandboxID, "runner_id", run.ID, "error", err)
		return nil, &codeCreateError{code: http.StatusInternalServerError, msg: "failed to store sandbox"}
	}
	releaseQuota(true)
	slog.InfoContext(ctx, "create code sandbox succeeded", "sandbox_id", sandboxID, "runner_id", run.ID)
	return created(record), nil
}

// deleteIdleCodeSandbox returns the sandbox if it became active while waiting
// for the lock. Otherwise it deletes it once pending writes have had time to land.
func deleteIdleCodeSandbox(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, found *store.SandboxRecord) (*store.SandboxRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, runnerCreateBudget)
	defer cancel()
	var refreshed *store.SandboxRecord
	var retryAfter int64
	deleted, err := deleteCodeSandbox(ctx, sandboxStore, reg, cfg, found.ID, func(rec *store.SandboxRecord) bool {
		if rec.TenantID != found.TenantID || rec.Name != found.Name {
			return false
		}
		now := time.Now()
		if !isPastIdleDeleteWindow(rec, cfg, now.Unix()) {
			if rec.DrainingSince == 0 {
				refreshed = rec
			}
			return false
		}
		window := codeIdleWindow(cfg, rec.IdleTimeoutMs)
		retryAfter = rec.LastActiveAt + idleSeconds(window) - codeDeleteCutoff(cfg, now)
		return retryAfter <= 0
	})
	observeDrainEndedByOtherDelete(mrec, deleted)
	if retryAfter > 0 {
		return nil, &codeCreateError{code: http.StatusServiceUnavailable, msg: "waiting for pending sandbox activity writes, retry", retryAfter: fmt.Sprint(retryAfter)}
	}
	var runnerErr *codeRunnerDeleteError
	if errors.As(err, &runnerErr) {
		slog.ErrorContext(ctx, "create code sandbox failed: delete the idle sandbox", "sandbox_id", found.ID, "runner_id", found.RunnerID, "error", err)
		return nil, &codeCreateError{code: http.StatusBadGateway, msg: "failed to delete idle sandbox"}
	}
	return refreshed, err
}

// Hold the general sandbox routes: create, list, get and delete. Also hold the
// reverse proxy that sends the sandbox routes that are not create, list, get or
// delete to the runner of the sandbox.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/google/uuid"
	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/grpctls"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

// generalSandboxStore is the store of the general sandbox routes.
type generalSandboxStore interface {
	Create(record *store.SandboxRecord) error
	GetAnyKind(id string) (*store.SandboxRecord, error)
	GetGeneralSandbox(id string) (*store.SandboxRecord, error)
	List(filter store.SandboxFilter) ([]*store.SandboxRecord, error)
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// sandboxDeleter deletes sandbox records of any kind.
type sandboxDeleter interface {
	Delete(id string) error
}

// tenantGetter reads tenants.
type tenantGetter interface {
	GetTenant(id string) (*store.Tenant, error)
}

// newRunnerTransport builds the transport the API uses to reach runner HTTP
// listeners, presenting the same client certificate it uses for control gRPC.
//
// Build it once per process: it owns the connection pool, so a transport per
// request would mean a fresh TLS handshake per request.
//
// Returns a nil RoundTripper when the control-plane material is unset, matching
// runnerControlTLS. LoadAPI requires all three files, so that only happens in
// tests, which then fall back to the default transport. The return type is the
// interface rather than *http.Transport so that nil case stays a nil interface,
// which is what ReverseProxy checks before substituting its default.
func newRunnerTransport(cfg *config.APIConfig) (http.RoundTripper, error) {
	if cfg.RunnerControlGRPCClientCAFile == "" {
		return nil, nil
	}
	// Deliberately no ServerName: one transport serves every runner, and with
	// ServerName empty net/http verifies each runner against the host in its own
	// advertised base URL (docs/security-model.md, "API to runner").
	tlsConf, err := grpctls.NewClientTLSConfig(
		cfg.RunnerControlGRPCClientCAFile,
		cfg.RunnerControlGRPCClientCertFile,
		cfg.RunnerControlGRPCClientKeyFile,
		"",
	)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// http.DefaultTransport takes a proxy from the environment.
	tr.Proxy = nil
	tr.TLSClientConfig = tlsConf
	// A connection silent for runnerPingAfter is pinged and closed when no
	// answer comes within runnerPingTimeout.
	const (
		runnerPingAfter   = 15 * time.Second
		runnerPingTimeout = 30 * time.Second
	)
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: runnerPingAfter, PingTimeout: runnerPingTimeout}
	return tr, nil
}

// proxyRoute says how sandboxProxyHandler treats a route. The zero value fits
// most routes.
type proxyRoute struct {
	// limitBody caps the request body at cfg.MaxFileBytes, for file uploads.
	limitBody bool
	// neverWakes marks a route the runner answers without starting a stopped
	// sandbox (execution DELETE), so a stopped sandbox on a cordoned runner is
	// proxied to rather than deleted.
	neverWakes bool
}

// sandboxProxyHandler proxies sandbox routes to the sandbox's runner.
func sandboxProxyHandler(sandboxStore generalSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, transport http.RoundTripper, activity *ActivityRecorder, mrec *metrics.APIRecorder) func(proxyRoute) http.HandlerFunc {
	return func(route proxyRoute) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			id := request.PathValue("id")
			if !isValidUUID(id) {
				writeError(writer, http.StatusBadRequest, "invalid sandbox id")
				return
			}

			rec, err := sandboxStore.GetGeneralSandbox(id)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the sandbox", err)
				return
			}
			if rec == nil || !canAccessSandbox(request, rec) {
				writeError(writer, http.StatusNotFound, "sandbox not found")
				return
			}

			// Fence before routing checks: a sandbox past its delete window is
			// 404 regardless of whether its row still has routing information.
			if isPastIdleDeleteWindow(rec, cfg, time.Now().Unix()) {
				writeError(writer, http.StatusNotFound, "sandbox not found")
				return
			}

			fields := obs.FieldsFrom(request.Context())
			fields.Add("sandbox_id", id, "runner_id", rec.RunnerID)

			// Before the routing checks: the delete goes over control gRPC, not
			// the runner's HTTP base. Status first: the registry read is a query
			// on Postgres.
			if !route.neverWakes && rec.Status == "stopped" && runnerCordoned(reg, rec.RunnerID) {
				deleteStoppedOnCordonedRunner(writer, request, sandboxStore, reg, cfg, mrec, id)
				return
			}

			targetURL, ok := runnerTarget(writer, rec)
			if !ok {
				return
			}
			proxy := newRunnerReverseProxy(targetURL, cfg.RunnerAPIKey, transport, runnerResponseHook(sandboxStore, activity, rec, fields))
			if route.limitBody {
				request.Body = http.MaxBytesReader(writer, request.Body, cfg.MaxFileBytes)
			}
			proxy.ServeHTTP(writer, request)
		}
	}
}

// runnerTarget returns the base URL of rec's runner. When there is none to
// proxy to, it answers 502 and returns false.
func runnerTarget(writer http.ResponseWriter, rec *store.SandboxRecord) (*url.URL, bool) {
	if rec.RunnerHTTPBase == "" {
		writeError(writer, http.StatusBadGateway, "sandbox has no runner routing information")
		return nil, false
	}

	// Re-check the scheme even though registration rejects non-https: this
	// record may predate that rule, and proxying to an http base would send
	// the runner API key in the clear, because Transport.TLSClientConfig
	// applies only to https URLs.
	targetURL, err := url.Parse(strings.TrimRight(rec.RunnerHTTPBase, "/"))
	if err != nil || !strings.EqualFold(targetURL.Scheme, "https") {
		writeError(writer, http.StatusBadGateway, "sandbox runner is not reachable over https")
		return nil, false
	}
	return targetURL, true
}

// runnerResponseHook returns the onResponse of a proxied sandbox request: it
// logs the time to first byte, drops the record of a sandbox the runner no
// longer knows, and otherwise counts the response as activity.
func runnerResponseHook(deleter sandboxDeleter, activity *ActivityRecorder, rec *store.SandboxRecord, fields *obs.Fields) func(*http.Response) {
	upstreamStart := time.Now()
	return func(resp *http.Response) {
		// Response headers are in, so for a streamed exec this is the time to
		// first byte rather than the full round trip.
		fields.Add("ttfb_ms", time.Since(upstreamStart).Milliseconds())
		if reapSandboxIfRunnerGone(deleter, rec.ID, resp) {
			return
		}
		trackSandboxActivity(activity, rec, resp)
	}
}

// State-managed handlers that coordinate with runner service

type SandboxResponse struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	LastActiveAt int64  `json:"last_active_at"`
	Ephemeral    bool   `json:"ephemeral"`
	Egress       string `json:"egress"`
	// TenantID is the owning tenant, or store.AdminTenantID for a sandbox
	// created with an admin key. A tenant only ever sees its own id here.
	TenantID string `json:"tenant_id"`
	// Volumes is the store's JSON of []volumes.SandboxVolume, as it is.
	Volumes json.RawMessage `json:"volumes,omitempty"`
}

type createSandboxRequest struct {
	ID        *string `json:"id"`
	Ephemeral bool    `json:"ephemeral"`
	Egress    *string `json:"egress"` // nil when left out; "" is the default, as on create
	// Volumes is nil when left out or null.
	Volumes []volumes.CreateVolumeRequest `json:"volumes"`
}

// maxCreateBodyBytes bounds the body of POST /sandboxes: 8 volumes with the
// longest names and mount paths take under 4 KiB.
const maxCreateBodyBytes = 16 << 10 // 16 KiB

func sandboxResponse(rec *store.SandboxRecord) *SandboxResponse {
	tenantID := rec.TenantID
	if store.IsAdminTenantID(tenantID) {
		// Rows from before tenants exist are backfilled on startup, but keep the
		// wire value canonical regardless of what the store holds.
		tenantID = store.AdminTenantID
	}
	return &SandboxResponse{
		ID:           rec.ID,
		Status:       rec.Status,
		CreatedAt:    rec.CreatedAt,
		LastActiveAt: rec.LastActiveAt,
		Ephemeral:    rec.Ephemeral,
		Egress:       rec.Egress,
		TenantID:     tenantID,
		Volumes:      json.RawMessage(rec.Volumes),
	}
}

// listTenantFilter reads the admin-only `tenant_id` query parameter of
// GET /sandboxes. ok is false when a response has already been written.
func listTenantFilter(writer http.ResponseWriter, request *http.Request, role authRole) (tenantID string, ok bool) {
	values := request.URL.Query()["tenant_id"]
	if len(values) == 0 {
		return "", true
	}
	// A tenant key's listing is already scoped to itself; accepting the
	// parameter from it would only offer a way to probe other tenants' ids.
	if role != roleAdmin {
		writeError(writer, http.StatusForbidden, "filtering by tenant_id requires an admin API key")
		return "", false
	}
	if len(values) != 1 {
		writeError(writer, http.StatusBadRequest, "tenant_id may be given once")
		return "", false
	}
	tenantID = values[0]
	if tenantID == store.AdminTenantID {
		return tenantID, true
	}
	if !isValidUUID(tenantID) {
		writeError(writer, http.StatusBadRequest, "invalid tenant_id: expected a tenant UUID or "+store.AdminTenantID)
		return "", false
	}
	return tenantID, true
}

func handleListSandboxes(sandboxStore generalSandboxStore) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		id, ok := authFromContext(request.Context())
		if !ok {
			writeError(writer, http.StatusUnauthorized, "invalid API key")
			return
		}
		// Explicit per role: a fallthrough here would hand a new role the
		// tenant listing (or, in create, the admin pseudo-tenant).
		if id.Role != roleAdmin && id.Role != roleTenant {
			writeError(writer, http.StatusForbidden, "sandbox access requires an admin or tenant API key")
			return
		}
		filter, ok := listTenantFilter(writer, request, id.Role)
		if !ok {
			return
		}
		var (
			records []*store.SandboxRecord
			err     error
		)
		sandboxFilter := store.KindFilter(sandboxkind.General)
		switch {
		case id.Role == roleTenant:
			sandboxFilter.TenantID = id.TenantID
		case filter != "":
			sandboxFilter.TenantID = filter
		}
		if id.Role == roleTenant && sandboxFilter.TenantID == "" {
			writeError(writer, http.StatusForbidden, "tenant API key without a tenant")
			return
		}
		records, err = sandboxStore.List(sandboxFilter)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to list sandboxes", err)
			return
		}
		resp := make([]*SandboxResponse, len(records))
		for index, rec := range records {
			resp[index] = sandboxResponse(rec)
		}
		writeJSON(writer, http.StatusOK, resp)
	}
}

func handleGetSandbox(sandboxStore generalSandboxStore, cfg *config.APIConfig) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid sandbox id")
			return
		}
		rec, err := sandboxStore.GetGeneralSandbox(id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the sandbox", err)
			return
		}
		if rec == nil || !canAccessSandbox(request, rec) {
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}
		if isPastIdleDeleteWindow(rec, cfg, time.Now().Unix()) {
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}
		writeJSON(writer, http.StatusOK, sandboxResponse(rec))
	}
}

func isPastIdleDeleteWindow(rec *store.SandboxRecord, cfg *config.APIConfig, now int64) bool {
	if rec == nil {
		return false
	}
	window := cfg.IdleDeleteAfter
	if rec.Kind == sandboxkind.Code {
		window = codeIdleWindow(cfg, rec.IdleTimeoutMs)
	} else if rec.Ephemeral {
		window = ephemeralIdleWindow(cfg)
	}
	return window > 0 && now > rec.LastActiveAt+idleSeconds(window)+idleSeconds(activityLag(cfg))
}

func runnerControlTLS(cfg *config.APIConfig) *runnerctl.TLS {
	if cfg.RunnerControlGRPCClientCAFile == "" {
		return nil
	}
	return &runnerctl.TLS{
		CAFile:     cfg.RunnerControlGRPCClientCAFile,
		CertFile:   cfg.RunnerControlGRPCClientCertFile,
		KeyFile:    cfg.RunnerControlGRPCClientKeyFile,
		ServerName: cfg.RunnerControlGRPCClientServerName,
	}
}

// runnerCreateBudget is the deadline for the runner create RPC, used instead of
// the client's request context: a client disconnect must not cancel the RPC,
// because the runner would finish the create anyway and the resulting sandbox,
// with no store row, would hold a slot that quota and the idle sweeper cannot
// see. The runtime's own create budget plus a margin for the round trip.
const runnerCreateBudget = runnerruntime.CreateBudget + time.Minute

func handleCreateSandbox(sandboxStore generalSandboxStore, tenants tenantGetter, reg registry.RunnerRegistry, cfg *config.APIConfig, rec *metrics.APIRecorder, quota *tenantQuota, attacher *volumes.Attacher) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { rec.ObserveSandboxOp(metrics.OpCreate, success) }()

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

		var req createSandboxRequest
		decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, maxCreateBodyBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(writer, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeError(writer, http.StatusBadRequest, "invalid request body")
			return
		}
		egressField := ""
		if req.Egress != nil {
			egressField = *req.Egress
		}
		egress, err := runnerruntime.ParseEgress(egressField)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err.Error())
			return
		}
		var requestedEgress *runnerruntime.Egress
		if req.Egress != nil {
			requestedEgress = &egress
		}
		if err := volumes.ValidateRequests(req.Volumes); err != nil {
			writeError(writer, http.StatusBadRequest, err.Error())
			return
		}

		sandboxID := generateUUID()
		if req.ID != nil {
			if !isValidUUID(*req.ID) {
				writeError(writer, http.StatusBadRequest, "invalid sandbox id")
				return
			}
			sandboxID = *req.ID

			unlock, err := sandboxStore.LockSandbox(request.Context(), sandboxID)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to lock the sandbox", err, "sandbox_id", sandboxID)
				return
			}
			defer unlock()

			// Any kind: the id of a sandbox of another kind is not free.
			existing, err := sandboxStore.GetAnyKind(sandboxID)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the sandbox", err, "sandbox_id", sandboxID)
				return
			}
			if existing != nil {
				if existing.Kind != sandboxkind.General || !canAccessSandbox(request, existing) {
					writeError(writer, http.StatusConflict, "sandbox id unavailable")
					return
				}
				if !isPastIdleDeleteWindow(existing, cfg, time.Now().Unix()) {
					success = writeExistingSandbox(writer, request, existing, requestedEgress, req.Volumes)
					return
				}
				if !deleteSandboxRecord(writer, request, sandboxStore, cfg, existing) {
					return
				}
			}
		}

		tenantID := store.AdminTenantID
		releaseQuota := func(bool) {}
		if authID.Role == roleTenant {
			tenantID = authID.TenantID
			tenant, err := tenants.GetTenant(tenantID)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the tenant", err, "tenant_id", tenantID)
				return
			}
			if tenant == nil {
				writeError(writer, http.StatusUnauthorized, "invalid API key")
				return
			}
			var ok bool
			releaseQuota, ok, err = quota.reserve(tenantID, tenant.MaxSandboxes)
			if err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to check the sandbox quota", err, "tenant_id", tenantID)
				return
			}
			if !ok {
				writeError(writer, http.StatusForbidden, "tenant sandbox quota exceeded")
				return
			}
		}
		// A create that is not saved frees its slot on return, after any
		// runner rollback; a saved one right after the save, below.
		defer releaseQuota(false)

		attachment, err := attacher.Prepare(request.Context(), req.Volumes)
		if err != nil {
			writeVolumeError(writer, request, err)
			return
		}
		requested := runnerruntime.CreateOptions{Egress: egress, Volumes: attachment.RunnerVolumes()}
		createOptionsJSON, err := json.Marshal(requested)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to create sandbox", err, "sandbox_id", sandboxID)
			return
		}

		obs.FieldsFrom(request.Context()).Add("sandbox_id", sandboxID)
		now := time.Now().Unix()
		placed, err := placeSandbox(request, reg, cfg, rec, sandboxID, string(createOptionsJSON),
			"tenant_id", tenantID, "ephemeral", req.Ephemeral, "egress", egress)
		if errors.Is(err, registry.ErrNoRunners) || errors.Is(err, errRunnersAtCapacity) {
			writeNoCapacity(writer, err)
			return
		}
		if err != nil {
			// placeSandbox has logged err, which can hold internal details.
			message := "failed to create sandbox"
			if status.Code(err) == codes.FailedPrecondition {
				message = "runner does not support the requested sandbox or volumes"
			}
			writeError(writer, http.StatusInternalServerError, message)
			return
		}
		run, gresp := placed.run, placed.resp
		controlAddr := run.ControlGRPCAddr
		tlsCfg := runnerControlTLS(cfg)
		// Undoes the runner create when the sandbox cannot be tracked as asked.
		// Fresh deadline: the create may have used up most of its own.
		rollbackRunnerCreate := func() {
			deleteCtx, cancelDelete := context.WithTimeout(context.WithoutCancel(request.Context()), runnerCreateBudget)
			delErr := runnerctl.DeleteSandbox(deleteCtx, controlAddr, cfg.RunnerAPIKey, tlsCfg, sandboxID)
			cancelDelete()
			if delErr != nil {
				slog.ErrorContext(
					request.Context(),
					"create sandbox failed: compensating runner delete, sandbox is untracked",
					"sandbox_id", sandboxID,
					"runner_id", run.ID,
					"runner_control_grpc_addr", controlAddr,
					"error", delErr,
				)
			}
		}

		// The runner echoes the options it applied; a runner from before egress
		// modes echoes nothing and applied the defaults. Anything but what was
		// asked for would leave the record saying one thing and the network
		// another, so the sandbox is removed rather than tracked.
		applied, err := parseAppliedCreateOptions(gresp.GetAppliedCreateOptionsJson())
		if err != nil || applied.Egress != requested.Egress {
			rollbackRunnerCreate()
			slog.ErrorContext(
				request.Context(),
				"create sandbox failed: runner did not apply the requested egress",
				"sandbox_id", sandboxID,
				"runner_id", run.ID,
				"requested_egress", egress,
				"applied_create_options_json", gresp.GetAppliedCreateOptionsJson(),
				"error", err,
			)
			writeError(writer, http.StatusBadGateway, "runner did not apply the requested egress")
			return
		}
		// A runner from before volumes echoes none, so the create fails.
		if err := attachment.Apply(applied.Volumes); err != nil {
			rollbackRunnerCreate()
			slog.ErrorContext(request.Context(), "create sandbox failed: runner did not apply the requested volumes",
				"sandbox_id", sandboxID, "runner_id", run.ID, "requested_volumes", requested.Volumes, "error", err)
			writeError(writer, http.StatusBadGateway, "runner did not apply the requested volumes")
			return
		}
		var volumesJSON []byte
		if len(attachment.Volumes) > 0 {
			// Plain structs of strings and bools always encode.
			volumesJSON, _ = json.Marshal(attachment.Volumes)
		}
		containerIP := gresp.GetContainerIp()

		record := &store.SandboxRecord{
			ID:                    sandboxID,
			Status:                "running",
			CreatedAt:             now,
			LastActiveAt:          now,
			ContainerIP:           containerIP,
			DaemonPort:            8081,
			RunnerID:              run.ID,
			RunnerHTTPBase:        strings.TrimRight(run.HTTPBaseURL, "/"),
			RunnerControlGRPCAddr: controlAddr,
			TenantID:              tenantID,
			Ephemeral:             req.Ephemeral,
			Egress:                string(egress),
			Kind:                  sandboxkind.General,
			Volumes:               string(volumesJSON),
		}
		if err := sandboxStore.Create(record); err != nil {
			rollbackRunnerCreate()
			// Unless the store refused the row, it may have been saved anyway,
			// say when a commit's reply was lost: count it as saved, the safe side.
			releaseQuota(!errors.Is(err, store.ErrTenantQuotaExceeded) && !errors.Is(err, store.ErrTenantNotFound))
			if existing, getErr := sandboxStore.GetAnyKind(sandboxID); getErr == nil && existing != nil {
				if existing.Kind != sandboxkind.General || !canAccessSandbox(request, existing) {
					writeError(writer, http.StatusConflict, "sandbox id unavailable")
					return
				}
				success = writeExistingSandbox(writer, request, existing, requestedEgress, req.Volumes)
				return
			}
			if errors.Is(err, store.ErrTenantQuotaExceeded) {
				// Passed the check above, but creates on other API pods
				// were saved first and filled the quota, or it was lowered.
				slog.WarnContext(
					request.Context(),
					"create sandbox refused: tenant quota filled by concurrent creates",
					"sandbox_id", sandboxID,
					"runner_id", run.ID,
					"tenant_id", tenantID,
				)
				writeError(writer, http.StatusForbidden, "tenant sandbox quota exceeded")
				return
			}
			slog.ErrorContext(
				request.Context(),
				"create sandbox failed: store record",
				"sandbox_id", sandboxID,
				"runner_id", run.ID,
				"container_ip", containerIP,
				"error", err,
			)
			if errors.Is(err, store.ErrTenantNotFound) {
				writeError(writer, http.StatusConflict, "tenant not found")
				return
			}
			writeError(writer, http.StatusInternalServerError, "failed to store sandbox")
			return
		}
		releaseQuota(true)
		for index, sandboxVolume := range attachment.Volumes {
			if sandboxVolume.Attached {
				rec.ObserveCreateVolume(metrics.VolumeAttached)
				continue
			}
			rec.ObserveCreateVolume(sandboxVolume.Reason)
			slog.InfoContext(request.Context(), "create sandbox: volume left out", "sandbox_id", sandboxID, "index", index,
				"name", sandboxVolume.Name, "digest", sandboxVolume.Digest, "reason", sandboxVolume.Reason)
		}
		slog.InfoContext(
			request.Context(),
			"create sandbox succeeded",
			"sandbox_id", sandboxID,
			"runner_id", run.ID,
			"container_ip", containerIP,
		)

		writeJSON(writer, http.StatusCreated, sandboxResponse(record))
		success = true
	}
}

// writeExistingSandbox answers a create whose id the caller already owns with
// that sandbox. Egress and volumes are fixed at creation, so those the request
// names have to be the sandbox's: a caller asking for none must not get an
// open sandbox back and take it for sealed, nor one without the volumes it
// asked for. requestedEgress is the request's parsed mode; it and
// requestedVolumes are nil when the request left them out, in which case
// whatever the sandbox has is fine.
func writeExistingSandbox(writer http.ResponseWriter, request *http.Request, existing *store.SandboxRecord, requestedEgress *runnerruntime.Egress, requestedVolumes []volumes.CreateVolumeRequest) bool {
	if requestedEgress != nil && string(*requestedEgress) != existing.Egress {
		writeError(writer, http.StatusConflict, "sandbox exists with egress "+existing.Egress)
		return false
	}
	if requestedVolumes != nil {
		var have []volumes.SandboxVolume
		if existing.Volumes != "" {
			if err := json.Unmarshal([]byte(existing.Volumes), &have); err != nil {
				writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the volumes of the sandbox", err, "sandbox_id", existing.ID)
				return false
			}
		}
		if !volumes.Matches(have, requestedVolumes) {
			writeErrorReason(writer, http.StatusConflict, "sandbox exists with other volumes", reasonSettingsMismatch)
			return false
		}
	}
	writeJSON(writer, http.StatusOK, sandboxResponse(existing))
	return true
}

// parseAppliedCreateOptions reads a runner's echo. Empty is a runner from
// before egress modes, which applied the defaults.
func parseAppliedCreateOptions(echo string) (*runnerruntime.AppliedCreateOptions, error) {
	applied := &runnerruntime.AppliedCreateOptions{}
	if strings.TrimSpace(echo) != "" {
		// Via &applied so a JSON null shows up as nil.
		if err := json.Unmarshal([]byte(echo), &applied); err != nil {
			return nil, err
		}
		if applied == nil {
			return nil, errors.New("applied create options: null")
		}
	}
	egress, err := runnerruntime.ParseEgress(string(applied.Egress))
	if err != nil {
		return nil, err
	}
	applied.Egress = egress
	return applied, nil
}

// writeVolumeError answers a create that failed because of its volumes.
func writeVolumeError(writer http.ResponseWriter, request *http.Request, err error) {
	var requestErr *volumes.RequestError
	var requiredErr *volumes.RequiredError
	switch {
	case errors.As(err, &requestErr):
		writeError(writer, http.StatusBadRequest, requestErr.Error())
	case errors.As(err, &requiredErr) && requiredErr.Reason == volumes.LeftOutStoreUnavailable:
		writeErrorReason(writer, http.StatusServiceUnavailable, requiredErr.Error(), "volume_"+requiredErr.Reason)
	case errors.As(err, &requiredErr):
		writeErrorReason(writer, http.StatusUnprocessableEntity, requiredErr.Error(), "volume_"+requiredErr.Reason)
	default:
		writeInternalError(writer, request, http.StatusInternalServerError, "failed to prepare the volumes", err)
	}
}

func deleteSandboxRecord(writer http.ResponseWriter, request *http.Request, sandboxStore generalSandboxStore, cfg *config.APIConfig, rec *store.SandboxRecord) bool {
	if err := runnerctl.DeleteSandbox(request.Context(), rec.RunnerControlGRPCAddr, cfg.RunnerAPIKey, runnerControlTLS(cfg), rec.ID); err != nil {
		writeInternalError(writer, request, http.StatusBadGateway, "failed to delete container", err, "sandbox_id", rec.ID, "runner_id", rec.RunnerID)
		return false
	}
	if err := sandboxStore.Delete(rec.ID); err != nil {
		writeInternalError(writer, request, http.StatusInternalServerError, "failed to delete sandbox", err, "sandbox_id", rec.ID, "runner_id", rec.RunnerID)
		return false
	}
	return true
}

func handleDeleteSandbox(sandboxStore generalSandboxStore, cfg *config.APIConfig, mrec *metrics.APIRecorder) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		id := request.PathValue("id")
		if !isValidUUID(id) {
			writeError(writer, http.StatusBadRequest, "invalid sandbox id")
			return
		}

		unlock, err := sandboxStore.LockSandbox(request.Context(), id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to lock the sandbox", err)
			return
		}
		defer unlock()

		rec, err := sandboxStore.GetGeneralSandbox(id)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to read the sandbox", err)
			return
		}
		if rec == nil || !canAccessSandbox(request, rec) {
			// Same 404 as GET for missing and inaccessible — do not leak
			// cross-tenant existence via 204 vs 404.
			writeError(writer, http.StatusNotFound, "sandbox not found")
			return
		}

		if !deleteSandboxRecord(writer, request, sandboxStore, cfg, rec) {
			return
		}

		writer.WriteHeader(http.StatusNoContent)
		success = true
	}
}

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func generateUUID() string {
	return uuid.New().String()
}

func isValidUUID(id string) bool {
	return id != "" && uuidRegex.MatchString(id)
}

// errRunnerRedirect marks a 3xx from the runner, which the proxy refuses: no
// runner route redirects, and relaying one would send a client, and the API key
// it holds, wherever a compromised runner points.
var errRunnerRedirect = errors.New("runner returned a redirect")

func newRunnerReverseProxy(runnerURL *url.URL, runnerAPIKey string, transport http.RoundTripper, onResponse func(*http.Response)) *httputil.ReverseProxy {
	target := *runnerURL
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&target)
			pr.Out.URL.Path = pr.In.URL.Path
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = target.Host
			if runnerAPIKey != "" {
				pr.Out.Header.Set("X-Api-Key", runnerAPIKey)
			} else {
				pr.Out.Header.Del("X-Api-Key")
			}
			// Forward the trace context we established, never the caller's raw
			// header, which LoggingMiddleware has already validated or replaced.
			if tp := obs.Traceparent(pr.In.Context()); tp != "" {
				pr.Out.Header.Set(obs.HeaderTraceparent, tp)
			} else {
				pr.Out.Header.Del(obs.HeaderTraceparent)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// Before the redirect check: a refused redirect still came from a
			// runner that authenticated with this certificate.
			if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
				grpctls.NotePeer(resp.TLS.PeerCertificates[0])
			}
			// Before onResponse, so a redirect never counts as sandbox activity.
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				loc := resp.Header.Get("Location")
				if len(loc) > 200 {
					loc = loc[:200]
				}
				obs.FieldsFrom(resp.Request.Context()).Add("runner_redirect_status", resp.StatusCode, "runner_redirect_location", loc)
				return errRunnerRedirect
			}
			if onResponse != nil {
				onResponse(resp)
			}
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(writer http.ResponseWriter, request *http.Request, err error) {
			if errors.Is(err, errRunnerRedirect) {
				writeError(writer, http.StatusBadGateway, err.Error())
				return
			}
			if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeError(writer, http.StatusBadRequest, "failed to read request body: "+maxBytesErr.Error())
				return
			}
			if strings.Contains(err.Error(), "request body too large") {
				writeError(writer, http.StatusBadRequest, "failed to read request body: http: request body too large")
				return
			}
			// A client that has gone is not a runner that failed.
			if request.Context().Err() == nil {
				slog.WarnContext(request.Context(), "proxy: runner request failed", "sandbox_id", request.PathValue("id"), "error", err)
			}
			writeError(writer, http.StatusServiceUnavailable, "runner unavailable")
		},
	}
}

// reapSandboxIfRunnerGone deletes the store record when the runner's response
// says it no longer knows the sandbox.
//
// It returns the runner's verdict, not the outcome of the delete: true means
// "the runner says this sandbox is gone", so a failed delete still returns
// true. Callers use that to skip trackSandboxActivity, because a gone response is
// never evidence of a working sandbox — counting it as activity would let a
// retrying client refresh last_active_at and keep the idle sweeper from ever
// reclaiming the row left behind.
func reapSandboxIfRunnerGone(deleter sandboxDeleter, sandboxID string, resp *http.Response) bool {
	if !sandboxproxy.RunnerReportsSandboxGone(resp) {
		return false
	}
	if err := deleter.Delete(sandboxID); err != nil {
		slog.Error("remove sandbox after runner not-found", "sandbox_id", sandboxID, "err", err)
		return true
	}
	slog.Info("removed sandbox record after runner not-found", "sandbox_id", sandboxID)
	return true
}

// trackSandboxActivity counts a response as sandbox activity until its body is
// closed. Server errors deliberately do not count. The idle sweeper only stops
// a sandbox once last_active_at has gone stale, and only deletes one it has
// already stopped, so a client retrying a broken sandbox must not be able to
// refresh last_active_at or flip the status back to running — either would
// keep the sweeper from ever reclaiming it.
func trackSandboxActivity(activity *ActivityRecorder, rec *store.SandboxRecord, resp *http.Response) {
	if resp.StatusCode >= http.StatusInternalServerError {
		return
	}
	end := activity.trackResponse(rec)
	// The upgrade path needs the body unwrapped. No runner route upgrades.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		end()
		return
	}
	resp.Body = activityBody{ReadCloser: resp.Body, end: end}
}

// silentRunnerDeleteBudget bounds the delete on a cordoned runner the registry
// no longer hears from. Such a runner is usually gone, and a live one finishes
// a delete it has received regardless. Var so tests can shrink it.
var silentRunnerDeleteBudget = 5 * time.Second

// runnerCordoned reports whether the registry has the runner cordoned.
func runnerCordoned(reg registry.RunnerRegistry, runnerID string) bool {
	run, ok := reg.Get(runnerID)
	return ok && run.Cordoned
}

// deleteStoppedOnCordonedRunner answers a request for a stopped sandbox on a
// cordoned runner instead of letting the runner wake it. A cordoned runner is
// usually about to be reimaged or removed, which takes the sandbox anyway, and a
// wake would put a running sandbox back on a runner a drain may already have
// counted empty. So the sandbox is deleted and the request gets 404: the client
// creates it again, and placement skips cordoned runners.
//
// A cordoned runner that can't be reached is taken to be in its reimage or
// already removed, so only the row is deleted: waiting for the runner would
// answer 503 until the idle delete. If the runner is still up, it keeps its
// copy of the sandbox until it restarts.
//
// It decides again under the sandbox lock, on a fresh read. Requests queued
// behind the delete find the row gone and get the same 404. One that finds the
// sandbox no longer stopped on a cordoned runner gets a 503, and its retry is
// proxied as usual. A delete that the runner fails keeps the row and answers
// 503 too, so the retry tries again.
func deleteStoppedOnCordonedRunner(writer http.ResponseWriter, req *http.Request, sandboxStore generalSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder, id string) {
	unlock, err := sandboxStore.LockSandbox(req.Context(), id)
	if err != nil {
		writeInternalError(writer, req, http.StatusInternalServerError, "failed to lock the sandbox", err, "sandbox_id", id)
		return
	}
	defer unlock()

	rec, err := sandboxStore.GetGeneralSandbox(id)
	if err != nil {
		writeInternalError(writer, req, http.StatusInternalServerError, "failed to read the sandbox", err, "sandbox_id", id)
		return
	}
	if rec == nil || !canAccessSandbox(req, rec) {
		writeError(writer, http.StatusNotFound, "sandbox not found")
		return
	}
	run, known := reg.Get(rec.RunnerID)
	if rec.Status != "stopped" || !known || !run.Cordoned {
		writeError(writer, http.StatusServiceUnavailable, "sandbox temporarily unavailable")
		return
	}

	slog.InfoContext(req.Context(), "refused wake on cordoned runner", "sandbox_id", id, "runner_id", rec.RunnerID)
	// The Postgres registry keeps the row, and the cordon, of a runner that is
	// long gone, so a silent runner gets only a short time to answer.
	silent := time.Since(run.LastSeen) > cfg.HeartbeatGrace
	budget := runnerLifecycleBudget
	if silent {
		budget = silentRunnerDeleteBudget
	}
	// Detached so a client that hangs up cannot cut the delete short.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), budget)
	defer cancel()
	reason := "cordoned_runner"
	err = runnerctl.DeleteSandbox(ctx, resolveControlAddr(rec, reg), cfg.RunnerAPIKey, runnerControlTLS(cfg), id)
	// The runner enforces the deadline too, so its DeadlineExceeded can arrive
	// before ctx's own timer fires.
	timedOut := ctx.Err() != nil || status.Code(err) == codes.DeadlineExceeded
	if runnerUnreachable(&runnerCallError{err: err}) || (silent && err != nil && timedOut) {
		slog.WarnContext(req.Context(), "cordoned runner unreachable, deleting the sandbox row only", "sandbox_id", id, "runner_id", rec.RunnerID, "silent", silent, "err", err)
		reason, err = "cordoned_runner_unreachable", nil
	}
	if err == nil {
		err = sandboxStore.Delete(id)
	}
	mrec.ObserveSandboxOp(metrics.OpCordonDelete, err == nil)
	if err != nil {
		slog.WarnContext(req.Context(), "delete stopped sandbox on cordoned runner failed", "sandbox_id", id, "runner_id", rec.RunnerID, "err", err)
		writeError(writer, http.StatusServiceUnavailable, "sandbox temporarily unavailable")
		return
	}
	logSandboxDeleted(id, rec.RunnerID, reason)
	writeError(writer, http.StatusNotFound, "sandbox not found")
}

// Package api implements the API gateway: authentication, tenant scoping, sandbox
// CRUD, proxying of exec and file requests to runners, and the idle sweeper.
package api

import (
	"errors"
	"net/http"

	"golang.org/x/sync/singleflight"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

// NewGatewayRouter creates the public API gateway that manages state and
// coordinates with registered runner services. If rec is enabled, HTTPMiddleware
// wraps the request chain, and its /metrics handler is mounted here unless
// cfg gives metrics a listener of their own. Proxied requests report sandbox
// activity to activity, which the caller runs.
func NewGatewayRouter(sandboxStore store.SandboxStore, cfg *config.APIConfig, reg registry.RunnerRegistry, rec *metrics.APIRecorder, activity *ActivityRecorder, opts ...RouterOption) (http.Handler, error) {
	if activity == nil {
		return nil, errors.New("api: an activity recorder is required")
	}
	var options routerOptions
	for _, opt := range opts {
		opt(&options)
	}
	runnerTransport, err := newRunnerTransport(cfg)
	if err != nil {
		return nil, err
	}
	quota := newTenantQuota(countTenantSandboxes(sandboxStore))
	sandboxProxy := sandboxProxyHandler(sandboxStore, reg, cfg, runnerTransport, activity, rec)
	keyCache := newAPIKeyCache(cfg.APIKeyCacheTTL)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"status":"ok"}`))
	})

	// A dedicated metrics port is served by NewMetricsRouter instead.
	if rec.Enabled() && cfg.MetricsOnMainListener() {
		mux.Handle("GET /metrics", metrics.Handler(rec.Registry()))
	}

	limitTenant := tenantLimit(limits.NewKeyedLimiter(cfg.MaxInflightPerTenant), rec)
	// Execution and task DELETEs have a limit of their own, so a tenant can cancel work
	// while its other requests fill theirs. Turning the tenant limit off turns
	// this one off too.
	maxDeletes := 0
	if cfg.MaxInflightPerTenant > 0 {
		maxDeletes = maxExecutionDeletesPerTenant
	}
	limitTenantDeletes := tenantLimit(limits.NewKeyedLimiter(maxDeletes), rec)
	servesGeneral := cfg.ServesSandboxKind(runnerruntime.KindGeneral)
	servesCode := cfg.ServesSandboxKind(runnerruntime.KindCode)
	// Without a volume store, no volume is found.
	attacher := volumes.NewAttacher(nil, nil, volume.KindTar)
	if options.sharedVolumes != nil {
		attacher = options.sharedVolumes.Attacher()
	}
	if servesGeneral {
		mux.HandleFunc("GET /sandboxes", handleListSandboxes(sandboxStore))
		// A create holds its slot until the runner is done, even after the
		// client has gone, so a burst of creates is bounded like any other
		// request.
		mux.HandleFunc("POST /sandboxes", limitTenant(handleCreateSandbox(sandboxStore, sandboxStore, reg, cfg, rec, quota, attacher)))
		mux.HandleFunc("GET /sandboxes/{id}", handleGetSandbox(sandboxStore, cfg))
		mux.HandleFunc("DELETE /sandboxes/{id}", handleDeleteSandbox(sandboxStore, cfg, rec))
	}
	if servesCode {
		mux.HandleFunc("POST /code/sandboxes", codeRequests(rec, "create", limitTenant(handleCreateCodeSandbox(sandboxStore, sandboxStore, reg, cfg, rec, quota, &singleflight.Group{}, attacher))))
		mux.HandleFunc("DELETE /code/sandboxes/{id}", handleDeleteCodeSandbox(sandboxStore, reg, cfg, rec, options.codeDrainer))
		mux.HandleFunc("DELETE /code/sandboxes/names/{name}", handleDeleteCodeSandboxByName(sandboxStore, reg, cfg, rec, options.codeDrainer))
		mux.HandleFunc("DELETE /code/sandbox-groups/{group}", handleDeleteCodeSandboxGroup(sandboxStore, reg, cfg, rec, options.codeDrainer))
	}

	mux.HandleFunc("GET /admin/tenants", handleListTenants(sandboxStore))
	mux.HandleFunc("POST /admin/tenants", handleCreateTenant(sandboxStore, cfg))
	mux.HandleFunc("GET /admin/tenants/{id}", handleGetTenant(sandboxStore))
	mux.HandleFunc("PATCH /admin/tenants/{id}", handleUpdateTenant(sandboxStore, cfg))
	mux.HandleFunc("DELETE /admin/tenants/{id}", handleDeleteTenant(sandboxStore, keyCache))
	mux.HandleFunc("GET /admin/tenants/{id}/keys", handleListTenantKeys(sandboxStore))
	mux.HandleFunc("POST /admin/tenants/{id}/keys", handleCreateTenantKey(sandboxStore))
	mux.HandleFunc("DELETE /admin/tenants/{id}/keys/{keyId}", handleRevokeTenantKey(sandboxStore, keyCache))
	mux.HandleFunc("GET /admin/scaler", handleGetScaler(cfg))
	mux.HandleFunc("GET /admin/runners", handleListRunners(reg))
	mux.HandleFunc("PUT /admin/runners/{id}/cordon", handleSetRunnerCordon(reg, cfg, cordonRunner))
	mux.HandleFunc("DELETE /admin/runners/{id}/cordon", handleSetRunnerCordon(reg, cfg, uncordonRunner))

	registerSharedVolumeRoutes(mux, options.sharedVolumes)

	proxy := limitTenant(sandboxProxy(proxyRoute{}))
	uploadProxy := limitTenant(sandboxProxy(proxyRoute{limitBody: true}))
	deleteExecutionProxy := limitTenantDeletes(sandboxProxy(proxyRoute{neverWakes: true}))

	if servesGeneral {
		mux.HandleFunc("POST /sandboxes/{id}/executions", proxy)
		mux.HandleFunc("GET /sandboxes/{id}/executions/{exec_id}", proxy)
		mux.HandleFunc("DELETE /sandboxes/{id}/executions/{exec_id}", deleteExecutionProxy)
		mux.HandleFunc("POST /sandboxes/{id}/files/copy", proxy)
		mux.HandleFunc("POST /sandboxes/{id}/files/move", proxy)
		mux.HandleFunc("GET /sandboxes/{id}/files", proxy)
		mux.HandleFunc("GET /sandboxes/{id}/files/content", proxy)
		mux.HandleFunc("PUT /sandboxes/{id}/files", uploadProxy)
		mux.HandleFunc("POST /sandboxes/{id}/files", uploadProxy)
		mux.HandleFunc("POST /sandboxes/{id}/files/archive", uploadProxy)
		mux.HandleFunc("DELETE /sandboxes/{id}/files", proxy)
		mux.HandleFunc("POST /sandboxes/{id}/mkdir", proxy)
		mux.HandleFunc("GET /sandboxes/{id}/stat", proxy)
	}

	if servesCode {
		codeProxy := codeSandboxProxyHandler(sandboxStore, cfg, runnerTransport, activity)
		mux.HandleFunc("POST /code/sandboxes/{id}/tasks", codeRequests(rec, "submit", limitTenant(codeProxy(codeProxyRoute{runnerSuffix: "/tasks", maxBody: codetask.MaxBodyBytes(cfg.MaxTaskInputBytes), refusesDraining: true}))))
		mux.HandleFunc("DELETE /code/sandboxes/{id}/tasks/{taskId}", codeRequests(rec, "cancel", limitTenantDeletes(codeProxy(codeProxyRoute{runnerSuffix: "/tasks", withTaskID: true}))))
		mux.HandleFunc("GET /code/sandboxes/{id}/tasks/{taskId}/outputs/{path...}", codeRequests(rec, "output", limitTenant(codeProxy(codeProxyRoute{runnerSuffix: "/tasks", withOutputFile: true}))))
	}

	var handler http.Handler = mux
	if rec.Enabled() {
		handler = metrics.HTTPMiddleware(rec)(handler)
	}
	handler = AuthMiddleware(cfg.APIKeys, cfg.ProvisionerKeys, cfg.ScalerKeys, cfg.VolumePublisherKeys, sandboxStore, keyCache)(handler)
	handler = publicPaths.RejectOtherMethods(handler)
	handler = LoggingMiddleware(handler)
	if cfg.EnableCORS {
		handler = CORSMiddleware(handler)
	}
	handler = RecoveryMiddleware(handler)
	return handler, nil
}

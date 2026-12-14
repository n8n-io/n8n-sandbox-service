package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/api/volumestore"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// accessClass tells which callers a route admits.
type accessClass string

const (
	// accessPublic needs no key.
	accessPublic accessClass = "public"
	// accessAdmin admits an admin key only.
	accessAdmin accessClass = "admin"
	// accessAdminOrProvisioner admits admin and provisioner keys.
	accessAdminOrProvisioner accessClass = "admin or provisioner"
	// accessAdminOrScaler admits admin and scaler keys.
	accessAdminOrScaler accessClass = "admin or scaler"
	// accessAdminOrVolumePublisher admits admin and volume publisher keys.
	accessAdminOrVolumePublisher accessClass = "admin or volume publisher"
	// accessOwnedByTenant admits admin and the tenant that owns the resource
	// in the path. Another tenant gets the 404 of a missing resource.
	accessOwnedByTenant accessClass = "owned by tenant"
	// accessScopedByKey admits admin and every tenant. The key decides what
	// the route returns or creates.
	accessScopedByKey accessClass = "scoped by key"
	// accessOtherListener is not on the gateway: another listener serves it.
	accessOtherListener accessClass = "other listener"
)

type callerKind string

const (
	callerNone            callerKind = "none"
	callerUnknown         callerKind = "unknown"
	callerAdmin           callerKind = "admin"
	callerProvisioner     callerKind = "provisioner"
	callerScaler          callerKind = "scaler"
	callerVolumePublisher callerKind = "volume publisher"
	callerOwnerTenant     callerKind = "owner tenant"
	callerOtherTenant     callerKind = "other tenant"
)

var allCallerKinds = []callerKind{callerNone, callerUnknown, callerAdmin, callerProvisioner, callerScaler, callerVolumePublisher, callerOwnerTenant, callerOtherTenant}

var allowedCallerKindsByClass = map[accessClass][]callerKind{
	accessPublic:                 allCallerKinds,
	accessAdmin:                  {callerAdmin},
	accessAdminOrProvisioner:     {callerAdmin, callerProvisioner},
	accessAdminOrScaler:          {callerAdmin, callerScaler},
	accessAdminOrVolumePublisher: {callerAdmin, callerVolumePublisher},
	accessOwnedByTenant:          {callerAdmin, callerOwnerTenant},
	accessScopedByKey:            {callerAdmin, callerOwnerTenant, callerOtherTenant},
}

// routeAccess is the access table entry of one route. In target and body,
// {sandbox}, {codeSandbox} and {codeName} name a resource of the owner tenant,
// and {tenant}, {keyID}, {runner} and {volume} name a fixture of the gateway.
type routeAccess struct {
	class  accessClass
	target string
	body   string
}

// accessByRoute has one entry for each route the API registers. A new route
// needs an entry, so that its access is checked against every key kind.
var accessByRoute = map[string]routeAccess{
	"GET /healthz": {class: accessPublic, target: "/healthz"},
	"GET /metrics": {class: accessPublic, target: "/metrics"},

	"GET /sandboxes":       {class: accessScopedByKey, target: "/sandboxes"},
	"POST /sandboxes":      {class: accessScopedByKey, target: "/sandboxes", body: `{}`},
	"POST /code/sandboxes": {class: accessScopedByKey, target: "/code/sandboxes", body: `{}`},

	"GET /sandboxes/{id}":                                       {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}"},
	"DELETE /sandboxes/{id}":                                    {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}"},
	"POST /sandboxes/{id}/executions":                           {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/executions", body: `{"command":"id"}`},
	"GET /sandboxes/{id}/executions/{exec_id}":                  {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/executions/exec-1"},
	"DELETE /sandboxes/{id}/executions/{exec_id}":               {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/executions/exec-1"},
	"POST /sandboxes/{id}/files/copy":                           {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files/copy", body: `{"src":"/tmp/a","dest":"/tmp/b"}`},
	"POST /sandboxes/{id}/files/move":                           {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files/move", body: `{"src":"/tmp/a","dest":"/tmp/b"}`},
	"GET /sandboxes/{id}/files":                                 {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files"},
	"GET /sandboxes/{id}/files/content":                         {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files/content?path=/tmp/x"},
	"PUT /sandboxes/{id}/files":                                 {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files?path=/tmp/x", body: "data"},
	"POST /sandboxes/{id}/files":                                {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files?path=/tmp/x", body: "data"},
	"POST /sandboxes/{id}/files/archive":                        {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files/archive?path=/tmp/x", body: "data"},
	"DELETE /sandboxes/{id}/files":                              {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/files?path=/tmp/x"},
	"POST /sandboxes/{id}/mkdir":                                {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/mkdir?path=/tmp/x"},
	"GET /sandboxes/{id}/stat":                                  {class: accessOwnedByTenant, target: "/sandboxes/{sandbox}/stat?path=/tmp/x"},
	"DELETE /code/sandboxes/{id}":                               {class: accessOwnedByTenant, target: "/code/sandboxes/{codeSandbox}"},
	"DELETE /code/sandboxes/names/{name}":                       {class: accessOwnedByTenant, target: "/code/sandboxes/names/{codeName}"},
	"POST /code/sandboxes/{id}/tasks":                           {class: accessOwnedByTenant, target: "/code/sandboxes/{codeSandbox}/tasks", body: `{}`},
	"DELETE /code/sandboxes/{id}/tasks/{taskId}":                {class: accessOwnedByTenant, target: "/code/sandboxes/{codeSandbox}/tasks/task-1"},
	"GET /code/sandboxes/{id}/tasks/{taskId}/outputs/{path...}": {class: accessOwnedByTenant, target: "/code/sandboxes/{codeSandbox}/tasks/task-1/outputs/out.txt"},

	"GET /admin/tenants":                      {class: accessAdmin, target: "/admin/tenants"},
	"GET /admin/tenants/{id}":                 {class: accessAdmin, target: "/admin/tenants/{tenant}"},
	"GET /admin/tenants/{id}/keys":            {class: accessAdmin, target: "/admin/tenants/{tenant}/keys"},
	"POST /admin/tenants/{id}/keys":           {class: accessAdmin, target: "/admin/tenants/{tenant}/keys"},
	"DELETE /admin/tenants/{id}/keys/{keyId}": {class: accessAdmin, target: "/admin/tenants/{tenant}/keys/{keyID}"},
	"GET /admin/scaler":                       {class: accessAdmin, target: "/admin/scaler"},
	"POST /admin/tenants":                     {class: accessAdminOrProvisioner, target: "/admin/tenants", body: `{"name":"new-tenant"}`},
	"PATCH /admin/tenants/{id}":               {class: accessAdminOrProvisioner, target: "/admin/tenants/{tenant}", body: `{"max_sandboxes":1}`},
	"DELETE /admin/tenants/{id}":              {class: accessAdminOrProvisioner, target: "/admin/tenants/{tenant}"},
	"GET /admin/runners":                      {class: accessAdminOrScaler, target: "/admin/runners"},
	"PUT /admin/runners/{id}/cordon":          {class: accessAdminOrScaler, target: "/admin/runners/{runner}/cordon"},
	"DELETE /admin/runners/{id}/cordon":       {class: accessAdminOrScaler, target: "/admin/runners/{runner}/cordon"},
	"GET /shared-volumes":                     {class: accessAdminOrVolumePublisher, target: "/shared-volumes"},
	"PUT /shared-volumes/{ref}":               {class: accessAdminOrVolumePublisher, target: "/shared-volumes/{volume}", body: "data"},
	"GET /shared-volumes/{ref}":               {class: accessAdminOrVolumePublisher, target: "/shared-volumes/{volume}"},
	"DELETE /shared-volumes/{ref}":            {class: accessAdminOrVolumePublisher, target: "/shared-volumes/{volume}"},
	"GET /volume-objects/{name...}":           {class: accessOtherListener, target: volumestore.LocalObjectPath + "object"},
}

// muxNotFoundBody starts the answer of the mux to a path without a handler.
const muxNotFoundBody = "404 page not found"

const (
	ownerSandboxID       = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	ownerCodeSandboxID   = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	adminCodeSandboxID   = "cccccccc-dddd-eeee-ffff-aaaaaaaaaaaa"
	ownerCodeSandboxName = "owner-code"
	missingSandboxID     = "11111111-2222-3333-4444-555555555555"
	missingCodeName      = "missing-code"
	routeAccessRunnerID  = "runner-1"
	// A valid digest that no volume has.
	routeAccessVolumeRef = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	unknownAPIKey        = "sbk_00000000_not-a-real-key"
)

// routeAccessGateway is a gateway with every key kind, the fixtures that the
// access table names, and a fake runner that counts the requests it gets.
type routeAccessGateway struct {
	router           http.Handler
	runnerHits       *atomic.Int64
	keysByCallerKind map[callerKind]string
	present          *strings.Replacer
	missing          *strings.Replacer
	ownerTenant      createTenantResponse
	store            store.SandboxStore
}

func newRouteAccessGateway(t *testing.T) *routeAccessGateway {
	t.Helper()
	var runnerHits atomic.Int64
	runner := newTestRunnerServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		runnerHits.Add(1)
		_, _ = writer.Write([]byte(`{}`))
	}))
	controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})

	sandboxStore, err := store.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sandboxStore.Close() })
	serviceCtx, shutdown := context.WithCancel(context.Background())
	t.Cleanup(shutdown)
	local, err := volumestore.NewLocal(filepath.Join(t.TempDir(), "volumes"), "https://api.test:8443", volumestore.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	volumeService := volumes.NewService(serviceCtx, sandboxStore, local, metrics.NewSharedVolumeRecorder(metrics.NewAPIRecorder( /* enabled= */ false)))

	runnerRegistry := registry.New(45 * time.Second)
	runnerRegistry.Upsert(routeAccessRunnerID, runner.URL, controlAddr, true, false, 8, 2, 0)

	router, err := NewGatewayRouter(sandboxStore, withRunnerTLS(&config.APIConfig{
		APIKeys:              map[string]struct{}{"admin-key": {}},
		ProvisionerKeys:      map[string]struct{}{"provisioner-key": {}},
		ScalerKeys:           map[string]struct{}{"scaler-key": {}},
		VolumePublisherKeys:  map[string]struct{}{"publisher-key": {}},
		RunnerAPIKey:         "runner-key",
		MaxFileBytes:         1024,
		DefaultMaxSandboxes:  50,
		MaxInflightPerTenant: 4,
		SandboxKinds:         generalAndCodeKinds,
	}), runnerRegistry, metrics.NewAPIRecorder( /* enabled= */ true), NewActivityRecorder(sandboxStore, nil), WithSharedVolumes(volumeService))
	if err != nil {
		t.Fatal(err)
	}

	ownerTenant := mintTenantKey(t, router, `{"name":"owner"}`)
	otherTenant := mintTenantKey(t, router, `{"name":"other"}`)
	now := time.Now().Unix()
	for _, record := range []*store.SandboxRecord{
		{ID: ownerSandboxID, Kind: store.KindGeneral},
		{ID: ownerCodeSandboxID, Kind: store.KindCode, Name: ownerCodeSandboxName, OptionsHash: "h", Ephemeral: true},
		// Delete by name looks in the tenant of the caller, so admin needs a sandbox of its own to find.
		{ID: adminCodeSandboxID, Kind: store.KindCode, Name: ownerCodeSandboxName, OptionsHash: "h", Ephemeral: true, TenantID: store.AdminTenantID},
	} {
		record.Status = "running"
		record.CreatedAt = now
		record.LastActiveAt = now
		if record.TenantID == "" {
			record.TenantID = ownerTenant.Tenant.ID
		}
		record.RunnerHTTPBase = runner.URL
		record.RunnerControlGRPCAddr = controlAddr
		if err := sandboxStore.Create(record); err != nil {
			t.Fatal(err)
		}
	}

	return &routeAccessGateway{
		router:     router,
		runnerHits: &runnerHits,
		keysByCallerKind: map[callerKind]string{
			callerNone:            "",
			callerUnknown:         unknownAPIKey,
			callerAdmin:           "admin-key",
			callerProvisioner:     "provisioner-key",
			callerScaler:          "scaler-key",
			callerVolumePublisher: "publisher-key",
			callerOwnerTenant:     ownerTenant.Key.APIKey,
			callerOtherTenant:     otherTenant.Key.APIKey,
		},
		present: strings.NewReplacer(
			"{sandbox}", ownerSandboxID,
			"{codeSandbox}", ownerCodeSandboxID,
			"{codeName}", ownerCodeSandboxName,
			"{tenant}", ownerTenant.Tenant.ID,
			"{keyID}", ownerTenant.Key.ID,
			"{runner}", routeAccessRunnerID,
			"{volume}", routeAccessVolumeRef,
		),
		missing: strings.NewReplacer(
			"{sandbox}", missingSandboxID,
			"{codeSandbox}", missingSandboxID,
			"{codeName}", missingCodeName,
		),
		ownerTenant: ownerTenant,
		store:       sandboxStore,
	}
}

func (gateway *routeAccessGateway) call(t *testing.T, method string, entry routeAccess, kind callerKind, replacer *strings.Replacer) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, gateway.router, method, replacer.Replace(entry.target), gateway.keysByCallerKind[kind], replacer.Replace(entry.body))
}

// wantDeniedStatus is the status of a key kind that the class does not admit.
func wantDeniedStatus(class accessClass, kind callerKind) int {
	switch {
	case kind == callerNone || kind == callerUnknown:
		return http.StatusUnauthorized
	case class == accessOwnedByTenant && kind == callerOtherTenant:
		return http.StatusNotFound
	default:
		return http.StatusForbidden
	}
}

func TestEveryRouteHasAnAccessEntry(t *testing.T) {
	patterns := registeredRoutes(t)
	if len(patterns) == 0 {
		t.Fatal("found no routes in the source: the test is broken")
	}
	for _, pattern := range patterns {
		if _, ok := accessByRoute[pattern]; !ok {
			t.Errorf("route %q has no entry in accessByRoute: add one with its access class and a request", pattern)
		}
	}
	for pattern, entry := range accessByRoute {
		if !slices.Contains(patterns, pattern) {
			t.Errorf("accessByRoute has an entry for %q, but the API registers no such route: remove it", pattern)
		}
		if entry.class == accessOtherListener {
			if _, ok := exemptionReasonsByRoute[pattern]; !ok {
				t.Errorf("route %q is on another listener, but is not in exemptionReasonsByRoute", pattern)
			}
		}
	}
}

func TestRouteAccessMatrix(t *testing.T) {
	for pattern, entry := range accessByRoute {
		t.Run(pattern, func(t *testing.T) {
			gateway := newRouteAccessGateway(t)
			method, _, _ := strings.Cut(pattern, " ")

			if entry.class == accessOtherListener {
				// The gateway does not serve the route, even to admin.
				if got := gateway.call(t, method, entry, callerAdmin, gateway.present); got.Code != http.StatusNotFound {
					t.Errorf("admin on a route of another listener = %d %s, want %d", got.Code, got.Body.String(), http.StatusNotFound)
				}
				return
			}

			allowedCallers := allowedCallerKindsByClass[entry.class]
			if allowedCallers == nil {
				t.Fatalf("unknown access class %q", entry.class)
			}
			// Denied kinds go first: an allowed call can delete the resource
			// or the key of another kind.
			for _, kind := range allCallerKinds {
				if slices.Contains(allowedCallers, kind) {
					continue
				}
				got := gateway.call(t, method, entry, kind, gateway.present)
				want := wantDeniedStatus(entry.class, kind)
				if got.Code != want {
					t.Errorf("%s key = %d %s, want %d", kind, got.Code, got.Body.String(), want)
				}
				if want == http.StatusNotFound {
					// Same answer as for an id that does not exist, so the status is no oracle.
					absent := gateway.call(t, method, entry, kind, gateway.missing)
					if absent.Code != got.Code || absent.Body.String() != got.Body.String() {
						t.Errorf("%s key: foreign resource (%d %s) differs from missing resource (%d %s)",
							kind, got.Code, strings.TrimSpace(got.Body.String()), absent.Code, strings.TrimSpace(absent.Body.String()))
					}
				}
			}
			if hits := gateway.runnerHits.Load(); hits != 0 {
				t.Errorf("denied requests reached the runner %d times, want 0", hits)
			}

			// Each allowed kind gets its own gateway: an earlier call can delete
			// the resource, and a later 404 would prove nothing.
			for _, kind := range allowedCallers {
				gateway := newRouteAccessGateway(t)
				got := gateway.call(t, method, entry, kind, gateway.present)
				if got.Code == http.StatusUnauthorized || got.Code == http.StatusForbidden {
					t.Errorf("%s key = %d %s, want an answer that is not 401 or 403", kind, got.Code, got.Body.String())
				}
				if got.Code == http.StatusMethodNotAllowed || strings.HasPrefix(got.Body.String(), muxNotFoundBody) {
					// A denial would come from the auth middleware even if no handler was registered.
					t.Errorf("%s key = %d %s: the router does not serve this route in the test gateway", kind, got.Code, got.Body.String())
				}
				if entry.class == accessOwnedByTenant && got.Code == http.StatusNotFound {
					t.Errorf("%s key = %d %s: the fixture is missing, so the denials above prove nothing", kind, got.Code, got.Body.String())
				}
			}
		})
	}
}

// A route scoped by key admits every tenant, so the key must decide what it
// shows and what it takes.
func TestScopedByKeyRoutesKeepTenantsApart(t *testing.T) {
	gateway := newRouteAccessGateway(t)
	otherKey := gateway.keysByCallerKind[callerOtherTenant]

	list := doJSON(t, gateway.router, http.MethodGet, "/sandboxes", otherKey, "")
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), ownerSandboxID) {
		t.Errorf("list as other tenant = %d %s, want 200 without the sandbox of the owner", list.Code, list.Body.String())
	}

	takeID := doJSON(t, gateway.router, http.MethodPost, "/sandboxes", otherKey, `{"id":"`+ownerSandboxID+`"}`)
	if takeID.Code != http.StatusConflict {
		t.Errorf("create with the id of the owner's sandbox as other tenant = %d %s, want %d", takeID.Code, takeID.Body.String(), http.StatusConflict)
	}
	record, err := gateway.store.GetGeneralSandbox(ownerSandboxID)
	if err != nil || record == nil || record.TenantID != gateway.ownerTenant.Tenant.ID {
		t.Errorf("sandbox of the owner after the create = %+v, %v, want it unchanged", record, err)
	}
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/api/volumes"
	"github.com/n8n-io/sandbox-service/internal/api/volumestore"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const codeCreateBody = `{"name":"scope-1","runtime":"n8n-js","runtimeVersion":"2.42.0","maxConcurrency":2,"memoryMb":1024,"idleTimeoutMs":30000,"maxAgeMs":60000}`

// codeTestRuntimeVolume is the runtime volume of codeCreateBody.
const codeTestRuntimeVolume = "code-runtime-n8n-js-2.42.0"

// newTestSharedVolumes keeps shared volumes in records and a local volume store.
func newTestSharedVolumes(t *testing.T, records store.SharedVolumes) *volumes.Service {
	t.Helper()
	objects, err := volumestore.NewLocal(t.TempDir(), "https://api.test:8443", volumestore.LocalOptions{})
	if err != nil {
		t.Fatalf("create volume store: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return volumes.NewService(ctx, records, objects, metrics.NewSharedVolumeRecorder(metrics.NewAPIRecorder(false)))
}

// publishCodeRuntimeVolume publishes a shared volume under name and returns
// its digest.
func publishCodeRuntimeVolume(t *testing.T, router http.Handler, adminKey, name string) string {
	t.Helper()
	data := sharedTar(t, name)
	req := httptest.NewRequest(http.MethodPut, sharedPath(data)+"?name="+name, bytes.NewReader(data))
	req.Header.Set("X-Api-Key", adminKey)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("publish %s: got %d body=%s", name, rr.Code, rr.Body.String())
	}
	return "sha256:" + sharedDigest(data)
}

func postCreateCodeSandbox(t *testing.T, router http.Handler, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/code/sandboxes", strings.NewReader(body))
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func decodeCodeSandbox(t *testing.T, rr *httptest.ResponseRecorder) codeSandboxResponse {
	t.Helper()
	var resp codeSandboxResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return resp
}

func TestCreateCodeSandboxIsIdempotentOnName(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("first create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	first := decodeCodeSandbox(t, rr)
	wantLimits := codeSandboxLimits{MaxConcurrency: 1, MemoryMb: 1024, IdleTimeoutMs: 30000}
	if !first.Created || first.Name != "scope-1" || first.State != "ready" || !isValidUUID(first.ID) || first.Limits != wantLimits {
		t.Fatalf("first create response = %+v", first)
	}

	rec := mustGet(t, sandboxStore, first.ID)
	if rec.Kind != sandboxkind.Code || rec.Name != "scope-1" || rec.TenantID != tenant.Tenant.ID ||
		!rec.Ephemeral || rec.Egress != "none" || rec.OptionsHash == "" ||
		rec.IdleTimeoutMs != 30000 || rec.MaxAgeMs != 60000 || rec.DrainingSince != 0 {
		t.Fatalf("stored record = %+v", rec)
	}
	sent, err := runnerruntime.ParseCreateOptions(fake.createOptionsJSON[0])
	if err != nil || sent.Egress != runnerruntime.EgressNone || sent.CodeOpts == nil || sent.CodeOpts.MemoryMB != 1024 || len(sent.Volumes) != 1 {
		t.Fatalf("create options = %q, %v; want egress none, 1024 MB and the runtime volume", fake.createOptionsJSON[0], err)
	}

	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("repeated create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusOK)
	}
	if again := decodeCodeSandbox(t, rr); again.ID != first.ID || again.Created || again.Limits != wantLimits {
		t.Fatalf("repeated create response = %+v, want id %s and created false", again, first.ID)
	}
	if createCount := fake.creates(); createCount != 1 {
		t.Fatalf("runner creates = %d, want 1", createCount)
	}
}

func TestCreateCodeSandboxOtherSettingsConflict(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	for _, body := range []string{
		strings.Replace(codeCreateBody, `"maxConcurrency":2`, `"maxConcurrency":3`, 1),
		strings.Replace(codeCreateBody, `"n8n-js"`, `"n8n-python"`, 1),
		strings.Replace(codeCreateBody, `"2.42.0"`, `"2.43.0"`, 1),
		strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":512`, 1),
		strings.Replace(codeCreateBody, `,"idleTimeoutMs":30000`, ``, 1),
		strings.Replace(codeCreateBody, `,"maxAgeMs":60000`, ``, 1),
	} {
		rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, body)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), reasonSettingsMismatch) {
			t.Fatalf("create %s: got %d body=%s, want %d %s", body, rr.Code, rr.Body.String(), http.StatusConflict, reasonSettingsMismatch)
		}
	}
}

// codeCreateBodyInGroup is codeCreateBody with a group.
func codeCreateBodyInGroup(group string) string {
	return strings.Replace(codeCreateBody, `{`, `{"group":"`+group+`",`, 1)
}

// A create stores the group. A later create of the name returns the current
// sandbox whatever its own group, and the sandbox keeps the group it has.
func TestCreateCodeSandboxKeepsGroupOfCurrentSandbox(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     string
		second    string
		wantGroup string
	}{
		{name: "group added", first: codeCreateBody, second: codeCreateBodyInGroup("abc:e:42")},
		{name: "group changed", first: codeCreateBodyInGroup("abc:e:42"), second: codeCreateBodyInGroup("abc:e:43"), wantGroup: "abc:e:42"},
		{name: "group removed", first: codeCreateBodyInGroup("abc:e:42"), second: codeCreateBody, wantGroup: "abc:e:42"},
		{name: "empty group", first: codeCreateBodyInGroup(""), second: codeCreateBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
			tenant := mintTenantKey(t, router, `{"name":"code"}`)

			rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, tc.first)
			if rr.Code != http.StatusCreated {
				t.Fatalf("first create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
			}
			id := decodeCodeSandbox(t, rr).ID
			if rec := mustGet(t, sandboxStore, id); rec.Group != tc.wantGroup {
				t.Fatalf("stored group = %q, want %q", rec.Group, tc.wantGroup)
			}

			rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, tc.second)
			if rr.Code != http.StatusOK || decodeCodeSandbox(t, rr).ID != id {
				t.Fatalf("second create: got %d body=%s, want %d with id %s", rr.Code, rr.Body.String(), http.StatusOK, id)
			}
			if rec := mustGet(t, sandboxStore, id); rec.Group != tc.wantGroup {
				t.Fatalf("group after the second create = %q, want %q", rec.Group, tc.wantGroup)
			}
			if n := fake.creates(); n != 1 {
				t.Fatalf("runner creates = %d, want 1", n)
			}
		})
	}
}

func TestCreateCodeSandboxNamesArePerTenant(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenantA := mintTenantKey(t, router, `{"name":"a"}`)
	tenantB := mintTenantKey(t, router, `{"name":"b"}`)

	rrA := postCreateCodeSandbox(t, router, tenantA.Key.APIKey, codeCreateBody)
	rrB := postCreateCodeSandbox(t, router, tenantB.Key.APIKey, codeCreateBody)
	if rrA.Code != http.StatusCreated || rrB.Code != http.StatusCreated {
		t.Fatalf("creates: got %d and %d, want %d for both", rrA.Code, rrB.Code, http.StatusCreated)
	}
	if decodeCodeSandbox(t, rrA).ID == decodeCodeSandbox(t, rrB).ID {
		t.Fatal("two tenants got the same sandbox for one name")
	}
}

func TestCreateCodeSandboxRejectsInvalidRequests(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, _, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	for name, body := range map[string]string{
		"empty":             ``,
		"not json":          `nope`,
		"trailing data":     codeCreateBody + `{}`,
		"unknown field":     strings.Replace(codeCreateBody, `{`, `{"labels":{"scopeKey":"w:1"},`, 1),
		"no name":           strings.Replace(codeCreateBody, `"name":"scope-1",`, ``, 1),
		"bad name":          strings.Replace(codeCreateBody, `"scope-1"`, `"a/b"`, 1),
		"long name":         strings.Replace(codeCreateBody, `"scope-1"`, `"`+strings.Repeat("a", 129)+`"`, 1),
		"dot name":          strings.Replace(codeCreateBody, `"scope-1"`, `"."`, 1),
		"dot dot name":      strings.Replace(codeCreateBody, `"scope-1"`, `".."`, 1),
		"bad group":         codeCreateBodyInGroup("a/b"),
		"long group":        codeCreateBodyInGroup(strings.Repeat("a", 129)),
		"dot group":         codeCreateBodyInGroup("."),
		"dot dot group":     codeCreateBodyInGroup(".."),
		"bad runtime":       strings.Replace(codeCreateBody, `"n8n-js"`, `"bash"`, 1),
		"no version":        strings.Replace(codeCreateBody, `"2.42.0"`, `""`, 1),
		"bad version":       strings.Replace(codeCreateBody, `"2.42.0"`, `"2 42"`, 1),
		"long version":      strings.Replace(codeCreateBody, `"2.42.0"`, `"`+strings.Repeat("1", 65)+`"`, 1),
		"version ends in .": strings.Replace(codeCreateBody, `"2.42.0"`, `"2.42."`, 1),
		"version ends in +": strings.Replace(codeCreateBody, `"2.42.0"`, `"2.42.0+"`, 1),
		"version ends in -": strings.Replace(codeCreateBody, `"2.42.0"`, `"2.42.0-"`, 1),
		"no maxConcurrency": strings.Replace(codeCreateBody, `"maxConcurrency":2,`, ``, 1),
		"negative memory":   strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":-1`, 1),
		"under min memory":  strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":63`, 1),
		"negative idle":     strings.Replace(codeCreateBody, `"idleTimeoutMs":30000`, `"idleTimeoutMs":-1`, 1),
		"negative max age":  strings.Replace(codeCreateBody, `"maxAgeMs":60000`, `"maxAgeMs":-1`, 1),
	} {
		if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d body=%s, want %d", name, rr.Code, rr.Body.String(), http.StatusBadRequest)
		}
	}
	if createCount := fake.creates(); createCount != 0 {
		t.Fatalf("runner creates = %d, want 0", createCount)
	}
}

// Admin keys share the admin pseudo-tenant, whose names are its own.
func TestCreateCodeSandboxWithAdminKey(t *testing.T) {
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	adminID := decodeCodeSandbox(t, rr).ID
	if rec := mustGet(t, sandboxStore, adminID); rec.TenantID != store.AdminTenantID || rec.Kind != sandboxkind.Code {
		t.Fatalf("stored record = %+v, want an admin-owned code sandbox", rec)
	}
	if rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody); rr.Code != http.StatusOK || decodeCodeSandbox(t, rr).ID != adminID {
		t.Fatalf("repeated admin create: got %d body=%s, want %d with id %s", rr.Code, rr.Body.String(), http.StatusOK, adminID)
	}
	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated || decodeCodeSandbox(t, rr).ID == adminID {
		t.Fatalf("tenant create of the admin's name: got %d body=%s, want %d with its own sandbox", rr.Code, rr.Body.String(), http.StatusCreated)
	}
}

func TestCreateCodeSandboxRejectsUnknownKey(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	if rr := postCreateCodeSandbox(t, router, "wrong-key", codeCreateBody); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusUnauthorized)
	}
}

func TestCreateCodeSandboxNoRunners(t *testing.T) {
	router, _ := newCodeTestGatewayOn(t, registry.New(45*time.Second), func(sandboxStore store.SandboxStore) store.SandboxStore { return sandboxStore }, func(*config.APIConfig) {})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), reasonNoCapacity) || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("create: got %d body=%s, want %d %s with Retry-After", rr.Code, rr.Body.String(), http.StatusServiceUnavailable, reasonNoCapacity)
	}
}

func TestCreateCodeSandboxCountsAgainstQuota(t *testing.T) {
	router, _, _ := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"capped","max_sandboxes":1}`)

	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	// The current sandbox of a name is returned at quota.
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusOK {
		t.Fatalf("repeated create at quota: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusOK)
	}
	other := strings.Replace(codeCreateBody, `"scope-1"`, `"scope-2"`, 1)
	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, other); rr.Code != http.StatusForbidden {
		t.Fatalf("create of another name at quota: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusForbidden)
	}
}

func TestCreateCodeSandboxRunnerDidNotApplyEgress(t *testing.T) {
	fake := &fakeSandboxControl{applied: func(string) string { return `{"egress":"public"}` }}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	if rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody); rr.Code != http.StatusBadGateway {
		t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadGateway)
	}
	if _, deleted := fake.calls(); len(deleted) != 1 {
		t.Fatalf("runner deletes = %v, want the rolled back create", deleted)
	}
	if stored, _ := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenant.Tenant.ID}); len(stored) != 0 {
		t.Fatalf("stored %d sandboxes, want none", len(stored))
	}
}

// A runner from before code sandboxes ignores the code options and starts a
// general sandbox. Its echo has no code, so the sandbox is rolled back.
func TestCreateCodeSandboxRunnerDidNotApplyCode(t *testing.T) {
	fake := &fakeSandboxControl{applied: func(string) string { return `{"egress":"none"}` }}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "does not support code sandboxes") {
		t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadGateway)
	}
	if _, deleted := fake.calls(); len(deleted) != 1 {
		t.Fatalf("runner deletes = %v, want the rolled back create", deleted)
	}
	if stored, _ := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenant.Tenant.ID}); len(stored) != 0 {
		t.Fatalf("stored %d sandboxes, want none", len(stored))
	}
}

// A runner refuses a code sandbox before it creates anything, so nothing is
// rolled back or stored.
func TestCreateCodeSandboxRunnerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "code sandboxes disabled", err: status.Error(codes.FailedPrecondition, "runner does not support code sandboxes"), wantCode: http.StatusBadGateway},
		{name: "settings the runner refuses", err: status.Error(codes.InvalidArgument, "memory_mb over the maximum"), wantCode: http.StatusBadGateway},
		{name: "runner not ready", err: status.Error(codes.Unavailable, "sandbox images not yet available"), wantCode: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{createErr: tc.err}
			router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
			tenant := mintTenantKey(t, router, `{"name":"code"}`)

			rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
			if rr.Code != tc.wantCode {
				t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if _, deleted := fake.calls(); len(deleted) != 0 {
				t.Fatalf("runner deletes = %v, want none", deleted)
			}
			if stored, _ := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenant.Tenant.ID}); len(stored) != 0 {
				t.Fatalf("stored %d sandboxes, want none", len(stored))
			}
		})
	}
}

// Errors other than the placement sentinels and the runner refusals can hold
// runner details, such as the Docker command line or a dial target, so the
// client gets a generic message.
func TestCodePlacementErrorHidesRunnerDetails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "runner error", err: fmt.Errorf("failed to create container: %w", status.Error(codes.Internal, "docker container create registry:5000/code-image"))},
		{name: "dial error", err: fmt.Errorf("failed to create container: %w", errors.New("runnerctl dial: tls: open /etc/runner-tls/ca.crt"))},
		{name: "no runners", err: registry.ErrNoRunners, want: registry.ErrNoRunners},
		{name: "runners at capacity", err: errRunnersAtCapacity, want: errRunnersAtCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := codePlacementError(tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("codePlacementError() = %v, want %v", got, tc.want)
				}
				return
			}
			var cerr *codeCreateError
			if !errors.As(got, &cerr) || cerr.code != http.StatusInternalServerError || cerr.msg != "failed to create sandbox" {
				t.Fatalf("codePlacementError() = %#v, want the generic 500", got)
			}
		})
	}
}

// A save that errored may still have saved the row. Its runner sandbox is kept
// when the row is there, so the name never points to a deleted sandbox, and
// deleted when it is not.
func TestCreateCodeSandboxReconcilesUnclearSave(t *testing.T) {
	for _, tc := range []struct {
		name        string
		save        bool
		wantCode    int
		wantDeletes int
	}{
		{name: "saved, reply lost", save: true, wantCode: http.StatusCreated},
		{name: "not saved", wantCode: http.StatusInternalServerError, wantDeletes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			router, sandboxStore := newCodeTestGateway(t, fake, func(wrappedStore store.SandboxStore) store.SandboxStore {
				return createErrStore{SandboxStore: wrappedStore, save: tc.save, err: errors.New("connection reset")}
			})
			tenant := mintTenantKey(t, router, `{"name":"code"}`)

			rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
			if rr.Code != tc.wantCode {
				t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if _, deleted := fake.calls(); len(deleted) != tc.wantDeletes {
				t.Fatalf("runner deletes = %v, want %d", deleted, tc.wantDeletes)
			}
			stored, err := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenant.Tenant.ID})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if tc.save != (len(stored) == 1) {
				t.Fatalf("stored = %v, want a row only when it was saved", stored)
			}
		})
	}
}

func TestDeleteIdleCodeSandboxReturnsRefreshedSandbox(t *testing.T) {
	router, sandboxStore, cfg := newIdleTestGateway(t, "admin-key", &fakeSandboxControl{})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	response := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	stale := mustGet(t, sandboxStore, decodeCodeSandbox(t, response).ID)
	// The first lookup saw an idle sandbox, but the locked read sees fresh activity.
	stale.LastActiveAt = time.Now().Add(-time.Minute).Unix()
	refreshed, err := deleteIdleCodeSandbox(t.Context(), sandboxStore, nil, cfg, nil, stale)
	if err != nil || refreshed == nil || refreshed.ID != stale.ID || refreshed.LastActiveAt <= stale.LastActiveAt {
		t.Fatalf("expected the refreshed sandbox without a retry, got %+v, err=%v", refreshed, err)
	}
}

// A name whose sandbox is past its idle window gets a new sandbox, and the old
// one is deleted.
func TestCreateCodeSandboxReplacesIdleSandbox(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, sandboxStore, _ := newIdleTestGateway(t, "admin-key", fake)
	tenant := mintTenantKey(t, router, `{"name":"code"}`)

	rr := postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
	}
	old := mustGet(t, sandboxStore, decodeCodeSandbox(t, rr).ID)
	if err := sandboxStore.Delete(old.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	old.LastActiveAt = time.Now().Add(-60 * time.Second).Unix()
	if err := sandboxStore.Create(old); err != nil {
		t.Fatalf("re-create: %v", err)
	}

	// A task admitted just before the fence may still have a pending write.
	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("create inside safety buffer: got %d body=%s", rr.Code, rr.Body.String())
	}
	// At 60 s idle, the default 65 s cutoff is five seconds away.
	delay, err := strconv.ParseInt(rr.Header().Get("Retry-After"), 10, 64)
	if err != nil || delay <= 0 || delay > 5 || time.Now().Unix()+delay < old.LastActiveAt+65 {
		t.Fatalf("Retry-After = %q, want seconds until the 65 s cutoff", rr.Header().Get("Retry-After"))
	}
	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("deleted inside safety buffer: %v", deleted)
	}
	if err := sandboxStore.Delete(old.ID); err != nil {
		t.Fatal(err)
	}
	old.LastActiveAt = time.Now().Add(-70 * time.Second).Unix()
	if err := sandboxStore.Create(old); err != nil {
		t.Fatal(err)
	}
	rr = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create after idle: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	if id := decodeCodeSandbox(t, rr).ID; id == old.ID {
		t.Fatal("got the idle sandbox back")
	}
	if _, deleted := fake.calls(); len(deleted) != 1 || deleted[0] != old.ID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, old.ID)
	}
	if mustGet(t, sandboxStore, old.ID) != nil {
		t.Fatal("idle sandbox still stored")
	}
}

// newCodeTestGateway is newIdleTestGateway with its store wrapped by wrap.
func newCodeTestGateway(t *testing.T, fake *fakeSandboxControl, wrap func(store.SandboxStore) store.SandboxStore) (http.Handler, store.SandboxStore) {
	t.Helper()
	return newCodeTestGatewayOn(t, newRegistryWithRunner(t, fake), wrap, func(*config.APIConfig) {})
}

// newCodeTestGatewayWith is newIdleTestGateway with its config changed by configure.
func newCodeTestGatewayWith(t *testing.T, fake *fakeSandboxControl, configure func(*config.APIConfig)) (http.Handler, store.SandboxStore) {
	t.Helper()
	return newCodeTestGatewayOn(t, newRegistryWithRunner(t, fake), func(sandboxStore store.SandboxStore) store.SandboxStore { return sandboxStore }, configure)
}

// newRegistryWithRunner returns a registry with one runner serving fake.
func newRegistryWithRunner(t *testing.T, fake *fakeSandboxControl) registry.RunnerRegistry {
	t.Helper()
	reg := registry.New(45 * time.Second)
	reg.Upsert("runner-1", "https://127.0.0.1:9", startFakeRunnerControl(t, fake), true, false, 10, 0, 0)
	return reg
}

// newCodeTestGatewayOn is newCodeTestGateway with the runners of reg and its
// config changed by configure.
func newCodeTestGatewayOn(t *testing.T, reg registry.RunnerRegistry, wrap func(store.SandboxStore) store.SandboxStore, configure func(*config.APIConfig)) (http.Handler, store.SandboxStore) {
	t.Helper()
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	cfg.MaxFileBytes = 1024
	cfg.DefaultMaxSandboxes = 50
	configure(cfg)
	router, err := NewGatewayRouter(wrap(sandboxStore), cfg, reg, metrics.NewAPIRecorder(false), NewActivityRecorder(sandboxStore, nil), WithSharedVolumes(newTestSharedVolumes(t, sandboxStore.(store.SharedVolumes))))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	publishCodeRuntimeVolume(t, router, "admin-key", codeTestRuntimeVolume)
	return router, sandboxStore
}

// getTenantCountingStore counts GetTenant calls, which a tenant's create makes
// once before it joins the creates of its name.
type getTenantCountingStore struct {
	store.SandboxStore
	calls *atomic.Int32
}

func (s getTenantCountingStore) GetTenant(id string) (*store.Tenant, error) {
	s.calls.Add(1)
	return s.SandboxStore.GetTenant(id)
}

// Concurrent creates of one name on one API pod share one runner create.
func TestCreateCodeSandboxConcurrentCreatesShareOneSandbox(t *testing.T) {
	const creates = 8
	var calls atomic.Int32
	allStarted := make(chan struct{})
	// The first runner create, and so the save, waits until every create has
	// got past its tenant lookup, so none can find the sandbox already saved
	// instead of joining the shared create.
	fake := &fakeSandboxControl{createHook: func(context.Context) {
		select {
		case <-allStarted:
		case <-time.After(10 * time.Second):
		}
	}}
	router, _ := newCodeTestGateway(t, fake, func(sandboxStore store.SandboxStore) store.SandboxStore {
		return getTenantCountingStore{SandboxStore: sandboxStore, calls: &calls}
	})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	calls.Store(0)

	responses := make([]*httptest.ResponseRecorder, creates)
	var wg sync.WaitGroup
	for index := range creates {
		wg.Go(func() { responses[index] = postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody) })
	}
	waitFor(t, "every create to look up its tenant", func() bool { return calls.Load() >= creates })
	close(allStarted)
	wg.Wait()

	assertOneSandboxForName(t, responses)
	if createCount := fake.creates(); createCount != 1 {
		t.Fatalf("runner creates = %d, want 1", createCount)
	}
}

// Concurrent creates of one name on two API pods both reach a runner. The one
// saved second deletes its runner sandbox and returns the one saved first.
func TestCreateCodeSandboxConcurrentCreatesAcrossPods(t *testing.T) {
	var arrived atomic.Int32
	bothArrived := make(chan struct{})
	fake := &fakeSandboxControl{createHook: func(context.Context) {
		if arrived.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(10 * time.Second):
		}
	}}
	routers, sandboxStore, _ := newIdleTestGatewayPods(t, "admin-key", fake, 2)
	tenant := mintTenantKey(t, routers[0], `{"name":"code"}`)

	responses := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for index := range responses {
		wg.Go(func() { responses[index] = postCreateCodeSandbox(t, routers[index], tenant.Key.APIKey, codeCreateBody) })
	}
	wg.Wait()

	id := assertOneSandboxForName(t, responses)
	if createCount := fake.creates(); createCount != 2 {
		t.Fatalf("runner creates = %d, want 2", createCount)
	}
	_, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] == id {
		t.Fatalf("runner deletes = %v, want the losing create, not %s", deleted, id)
	}
	if stored, _ := sandboxStore.List(store.SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenant.Tenant.ID}); len(stored) != 1 || stored[0].ID != id {
		t.Fatalf("stored = %v, want only %s", stored, id)
	}
}

// assertOneSandboxForName checks that responses are one 201 and otherwise 200,
// all for the same sandbox, and returns its id.
func assertOneSandboxForName(t *testing.T, responses []*httptest.ResponseRecorder) string {
	t.Helper()
	id := ""
	created := 0
	for _, rr := range responses {
		switch rr.Code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("create: got %d body=%s", rr.Code, rr.Body.String())
		}
		resp := decodeCodeSandbox(t, rr)
		if resp.Created != (rr.Code == http.StatusCreated) {
			t.Fatalf("created = %v with status %d", resp.Created, rr.Code)
		}
		if id == "" {
			id = resp.ID
		} else if resp.ID != id {
			t.Fatalf("creates got sandboxes %s and %s", id, resp.ID)
		}
	}
	if created != 1 {
		t.Fatalf("%d creates answered 201, want 1", created)
	}
	return id
}

// A create does not get the failure of a create in progress with other
// settings: it runs its own create.
func TestCreateCodeSandboxDoesNotShareAFailureWithOtherSettings(t *testing.T) {
	var runnerCreates, tenantLookups atomic.Int32
	release := make(chan struct{})
	fake := &fakeSandboxControl{createErr: status.Error(codes.Internal, "runner broke")}
	fake.createHook = func(context.Context) {
		if runnerCreates.Add(1) > 1 {
			fake.mu.Lock()
			fake.createErr = nil
			fake.mu.Unlock()
			return
		}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}
	router, _ := newCodeTestGateway(t, fake, func(sandboxStore store.SandboxStore) store.SandboxStore {
		return getTenantCountingStore{SandboxStore: sandboxStore, calls: &tenantLookups}
	})
	tenant := mintTenantKey(t, router, `{"name":"code"}`)
	tenantLookups.Store(0)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody) }()
	waitFor(t, "the first create to reach the runner", func() bool { return runnerCreates.Load() == 1 })
	other := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		other <- postCreateCodeSandbox(t, router, tenant.Key.APIKey, strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":512`, 1))
	}()
	waitFor(t, "the other create to look up its tenant", func() bool { return tenantLookups.Load() >= 2 })
	close(release)

	if rr := <-first; rr.Code != http.StatusInternalServerError {
		t.Fatalf("first create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusInternalServerError)
	}
	if rr := <-other; rr.Code != http.StatusCreated {
		t.Fatalf("create with other settings: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
}

// A create waits for a create of its name in progress, so it never takes a
// second quota slot for the name.
func TestCreateCodeSandboxAtQuotaWaitsForACreateWithOtherSettings(t *testing.T) {
	var tenantLookups atomic.Int32
	arrived := make(chan struct{})
	release := make(chan struct{})
	fake := &fakeSandboxControl{createHook: func(context.Context) {
		close(arrived)
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}}
	router, _ := newCodeTestGateway(t, fake, func(sandboxStore store.SandboxStore) store.SandboxStore {
		return getTenantCountingStore{SandboxStore: sandboxStore, calls: &tenantLookups}
	})
	tenant := mintTenantKey(t, router, `{"name":"capped","max_sandboxes":1}`)
	tenantLookups.Store(0)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postCreateCodeSandbox(t, router, tenant.Key.APIKey, codeCreateBody) }()
	<-arrived
	other := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		other <- postCreateCodeSandbox(t, router, tenant.Key.APIKey, strings.Replace(codeCreateBody, `"memoryMb":1024`, `"memoryMb":512`, 1))
	}()
	waitFor(t, "the other create to look up its tenant", func() bool { return tenantLookups.Load() >= 2 })
	close(release)

	if rr := <-first; rr.Code != http.StatusCreated {
		t.Fatalf("first create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	if rr := <-other; rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), reasonSettingsMismatch) {
		t.Fatalf("create with other settings: got %d body=%s, want %d %s", rr.Code, rr.Body.String(), http.StatusConflict, reasonSettingsMismatch)
	}
}

func TestCreateCodeSandboxLimits(t *testing.T) {
	limits := func(cfg *config.APIConfig) {
		cfg.CodeMaxConcurrency = 4
		cfg.CodeMaxMemoryMB = 512
		cfg.CodeMaxIdleTimeout = 45500*time.Millisecond + 900*time.Microsecond
	}
	body := func(maxConcurrency, memoryMb, idleTimeoutMs string) string {
		replaced := strings.Replace(codeCreateBody, `"maxConcurrency":2`, `"maxConcurrency":`+maxConcurrency, 1)
		replaced = strings.Replace(replaced, `"memoryMb":1024`, `"memoryMb":`+memoryMb, 1)
		return strings.Replace(replaced, `"idleTimeoutMs":30000`, `"idleTimeoutMs":`+idleTimeoutMs, 1)
	}

	for name, test := range map[string]struct {
		body string
		want string
	}{
		"maxConcurrency over the maximum": {body("5", "512", "45500"), "invalid maxConcurrency: must be at most 4"},
		"memoryMb over the maximum":       {body("4", "513", "45500"), "invalid memoryMb: must be at most 512"},
		"idleTimeoutMs over the maximum":  {body("4", "512", "45501"), "invalid idleTimeoutMs: must be at most 45500"},
	} {
		fake := &fakeSandboxControl{}
		router, _ := newCodeTestGatewayWith(t, fake, limits)
		rr := postCreateCodeSandbox(t, router, "admin-key", test.body)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), test.want) {
			t.Errorf("%s: got %d body=%s, want %d %q", name, rr.Code, rr.Body.String(), http.StatusBadRequest, test.want)
		}
		if createCount := fake.creates(); createCount != 0 {
			t.Errorf("%s: runner creates = %d, want 0", name, createCount)
		}
	}

	router, _ := newCodeTestGatewayWith(t, &fakeSandboxControl{}, limits)
	want := codeSandboxLimits{MaxConcurrency: 1, MemoryMb: 512, IdleTimeoutMs: 45500}
	for _, wantCode := range []int{http.StatusCreated, http.StatusOK} {
		rr := postCreateCodeSandbox(t, router, "admin-key", body("4", "512", "45500"))
		if rr.Code != wantCode || decodeCodeSandbox(t, rr).Limits != want {
			t.Fatalf("create at the maximums: got %d body=%s, want %d with limits %+v", rr.Code, rr.Body.String(), wantCode, want)
		}
	}

	// An omitted timeout uses the ephemeral window.
	want.IdleTimeoutMs = idleSweepConfig().IdleStopAfter.Milliseconds()
	noIdle := strings.Replace(strings.Replace(body("1", "64", "0"), `,"idleTimeoutMs":0`, ``, 1), `"scope-1"`, `"scope-2"`, 1)
	rr := postCreateCodeSandbox(t, router, "admin-key", noIdle)
	if want.MemoryMb = 64; rr.Code != http.StatusCreated || decodeCodeSandbox(t, rr).Limits != want {
		t.Fatalf("create without idleTimeoutMs: got %d body=%s, want %d with limits %+v", rr.Code, rr.Body.String(), http.StatusCreated, want)
	}
}

// A maximum applies when a sandbox is created. A maximum lowered later does
// not refuse the current sandbox of a name.
func TestCreateCodeSandboxKeepsSandboxAboveALoweredMaximum(t *testing.T) {
	fake := &fakeSandboxControl{}
	router, _, cfg := newIdleTestGateway(t, "admin-key", fake)

	rr := postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusCreated)
	}
	id := decodeCodeSandbox(t, rr).ID
	cfg.CodeMaxMemoryMB = 512

	rr = postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)
	if rr.Code != http.StatusOK || decodeCodeSandbox(t, rr).ID != id {
		t.Fatalf("repeated create: got %d body=%s, want %d with id %s", rr.Code, rr.Body.String(), http.StatusOK, id)
	}
	rr = postCreateCodeSandbox(t, router, "admin-key", strings.Replace(codeCreateBody, `"scope-1"`, `"scope-2"`, 1))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create of another name: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadRequest)
	}
	if createCount := fake.creates(); createCount != 1 {
		t.Fatalf("runner creates = %d, want 1", createCount)
	}
}

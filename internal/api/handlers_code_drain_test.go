package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func shrinkCodeDrainStoreTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	prev := codeDrainStoreTimeout
	codeDrainStoreTimeout = timeout
	t.Cleanup(func() { codeDrainStoreTimeout = prev })
}

// codeDrainGatewayConfig is the config of a gateway with the keys of each
// role.
func codeDrainGatewayConfig() *config.APIConfig {
	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	cfg.ProvisionerKeys = map[string]struct{}{"provisioner-key": {}}
	cfg.ScalerKeys = map[string]struct{}{"scaler-key": {}}
	cfg.VolumePublisherKeys = map[string]struct{}{"publisher-key": {}}
	cfg.DefaultMaxSandboxes = 50
	return cfg
}

// newCodeDrainTestGateway returns a gateway that serves the drain route, and
// its store. The routes use the store that wrap returns, if wrap is not nil.
// Make the stand-in runners first, so that the drain jobs end before the
// runners close.
func newCodeDrainTestGateway(t *testing.T, cfg *config.APIConfig, wrap func(store.SandboxStore) store.SandboxStore) (http.Handler, store.SandboxStore) {
	t.Helper()
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	routed := sandboxStore
	if wrap != nil {
		routed = wrap(sandboxStore)
	}
	router, err := NewGatewayRouter(routed, cfg, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sandboxStore, nil), WithCodeDrainer(drainer))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, sandboxStore
}

func postCodeDrain(ctx context.Context, router http.Handler, apiKey, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/code/sandbox-drains", strings.NewReader(body))
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func codeDrainBody(t *testing.T, groups ...string) string {
	t.Helper()
	body, err := json.Marshal(map[string][]string{"groups": groups})
	if err != nil {
		t.Fatalf("encode drain body: %v", err)
	}
	return string(body)
}

// seedGroupedCodeSandbox saves a code sandbox of the tenant in the group, on
// the runner at runnerURL, and returns its id.
func seedGroupedCodeSandbox(t *testing.T, sandboxStore store.SandboxStore, tenantID, group, runnerURL string, drainingSince int64) string {
	t.Helper()
	now := time.Now().Unix()
	id := uuid.New().String()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID:                    id,
		Status:                "running",
		CreatedAt:             now,
		LastActiveAt:          now,
		RunnerHTTPBase:        runnerURL,
		RunnerControlGRPCAddr: "127.0.0.1:9",
		TenantID:              tenantID,
		Ephemeral:             true,
		Kind:                  store.KindCode,
		Name:                  "name-" + id,
		Group:                 group,
		OptionsHash:           "h",
		DrainingSince:         drainingSince,
	}); err != nil {
		t.Fatalf("seed grouped code sandbox: %v", err)
	}
	return id
}

// keepDrainOpen answers like the runner of a daemon that has work: it keeps
// the drain open until the caller goes away.
func keepDrainOpen(_ http.ResponseWriter, req *http.Request) {
	<-req.Context().Done()
}

// drainedSandboxIDs returns the ids of the sandboxes that runner got a drain
// for, sorted.
func drainedSandboxIDs(runner *drainRunner) []string {
	var ids []string
	for _, drain := range runner.drains() {
		ids = append(ids, strings.TrimSuffix(strings.TrimPrefix(drain.path, "/sandboxes/"), "/drain"))
	}
	slices.Sort(ids)
	return ids
}

func waitForDrainsOf(t *testing.T, runner *drainRunner, ids ...string) {
	t.Helper()
	want := slices.Sorted(slices.Values(ids))
	waitFor(t, "the drains of the sandboxes", func() bool { return len(runner.drains()) >= len(want) })
	if got := drainedSandboxIDs(runner); !slices.Equal(got, want) {
		t.Fatalf("drained sandboxes = %v, want %v", got, want)
	}
}

func assertDraining(t *testing.T, sandboxStore store.SandboxStore, want bool, ids ...string) {
	t.Helper()
	for _, id := range ids {
		rec := mustGet(t, sandboxStore, id)
		if rec == nil {
			t.Fatalf("sandbox %s is gone", id)
		}
		if rec.IsDraining() != want {
			t.Fatalf("sandbox %s draining = %t, want %t", id, rec.IsDraining(), want)
		}
	}
}

// The sandboxes of the caller's tenant that have one of the groups become
// draining at the time of the request, and each one gets a drain on its
// runner. A sandbox of another group or with no group stays as it is. The
// answer is 202 with no body.
func TestDrainCodeSandboxGroupsDrainsTheSandboxesOfTheGroups(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	tenant := mintTenantKey(t, router, `{"name":"owner"}`)
	draining := []string{
		seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.URL, 0),
		seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.URL, 0),
		seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:43", runner.URL, 0),
	}
	otherGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:44", runner.URL, 0)
	noGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "", runner.URL, 0)

	before := time.Now().Unix()
	rr := postCodeDrain(context.Background(), router, tenant.Key.APIKey, codeDrainBody(t, "abc:e:42", "abc:e:43", "abc:e:99"))
	after := time.Now().Unix()

	if rr.Code != http.StatusAccepted || rr.Body.Len() != 0 {
		t.Fatalf("drain: got %d body=%q, want %d and no body", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	for _, id := range draining {
		if since := mustGet(t, sandboxStore, id).DrainingSince; since < before || since > after {
			t.Fatalf("sandbox %s drains since %d, want a time from %d to %d", id, since, before, after)
		}
	}
	assertDraining(t, sandboxStore, false, otherGroup, noGroup)
	waitForDrainsOf(t, runner, draining...)
}

// A request for groups that are draining is accepted. A sandbox that is
// draining keeps the time it started to drain and gets no new drain.
func TestDrainCodeSandboxGroupsCanBeRepeated(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	since := time.Now().Add(-time.Minute).Unix()
	alreadyDraining := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, since)
	current := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)

	for range 2 {
		rr := postCodeDrain(context.Background(), router, "admin-key", codeDrainBody(t, "abc:e:42"))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
		}
	}

	if got := mustGet(t, sandboxStore, alreadyDraining).DrainingSince; got != since {
		t.Fatalf("draining sandbox drains since %d, want %d as before", got, since)
	}
	assertDraining(t, sandboxStore, true, current)
	// The drain of a later request shows that the two requests started no
	// other drain.
	later := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:43", runner.URL, 0)
	postCodeDrain(context.Background(), router, "admin-key", codeDrainBody(t, "abc:e:43"))
	waitForDrainsOf(t, runner, current, later)
}

// A key drains only the sandboxes of its own tenant. An admin key drains only
// the sandboxes of the admin tenant.
func TestDrainCodeSandboxGroupsDrainsOnlyTheTenantOfTheCaller(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	owner := mintTenantKey(t, router, `{"name":"owner"}`)
	other := mintTenantKey(t, router, `{"name":"other"}`)
	ofOwner := seedGroupedCodeSandbox(t, sandboxStore, owner.Tenant.ID, "abc:e:42", runner.URL, 0)
	onlyOfOwner := seedGroupedCodeSandbox(t, sandboxStore, owner.Tenant.ID, "only-owner", runner.URL, 0)
	ofOther := seedGroupedCodeSandbox(t, sandboxStore, other.Tenant.ID, "abc:e:42", runner.URL, 0)
	ofAdmin := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)

	for _, step := range []struct {
		caller, apiKey string
		draining       []string
		notDraining    []string
	}{
		{"the other tenant", other.Key.APIKey, []string{ofOther}, []string{ofOwner, onlyOfOwner, ofAdmin}},
		{"an admin key", "admin-key", []string{ofOther, ofAdmin}, []string{ofOwner, onlyOfOwner}},
		{"the owner", owner.Key.APIKey, []string{ofOther, ofAdmin, ofOwner, onlyOfOwner}, nil},
	} {
		rr := postCodeDrain(context.Background(), router, step.apiKey, codeDrainBody(t, "abc:e:42", "only-owner"))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("drain of %s: got %d body=%s, want %d", step.caller, rr.Code, rr.Body.String(), http.StatusAccepted)
		}
		assertDraining(t, sandboxStore, true, step.draining...)
		assertDraining(t, sandboxStore, false, step.notDraining...)
		waitForDrainsOf(t, runner, step.draining...)
	}
}

// The handler goes on when the client has left: the sandboxes become draining
// and get their drain.
func TestDrainCodeSandboxGroupsGoesOnWhenTheClientLeaves(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)
	clientGone, cancel := context.WithCancel(context.Background())
	cancel()

	rr := postCodeDrain(clientGone, router, "admin-key", codeDrainBody(t, "abc:e:42"))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDraining(t, sandboxStore, true, id)
	waitForDrainsOf(t, runner, id)
}

// drainStoreStandIn is a store whose drain operation is setDraining.
type drainStoreStandIn struct {
	store.SandboxStore
	setDraining func(ctx context.Context) ([]*store.SandboxRecord, error)
}

func (s drainStoreStandIn) SetCodeSandboxGroupsDraining(ctx context.Context, _ string, _ []string, _ int64) ([]*store.SandboxRecord, error) {
	return s.setDraining(ctx)
}

// withDrainOperation returns a store wrapper whose drain operation is
// setDraining.
func withDrainOperation(setDraining func(ctx context.Context) ([]*store.SandboxRecord, error)) func(store.SandboxStore) store.SandboxStore {
	return func(s store.SandboxStore) store.SandboxStore {
		return drainStoreStandIn{SandboxStore: s, setDraining: setDraining}
	}
}

// When the store fails, or does not answer in codeDrainStoreTimeout, the
// answer is a 500 with no detail of the store. The log has the detail.
func TestDrainCodeSandboxGroupsFailsWithoutStoreDetails(t *testing.T) {
	shrinkCodeDrainStoreTimeout(t, 50*time.Millisecond)
	for name, setDraining := range map[string]func(ctx context.Context) ([]*store.SandboxRecord, error){
		"the store fails": func(context.Context) ([]*store.SandboxRecord, error) {
			return nil, errors.New("store detail")
		},
		"the store does not answer": func(ctx context.Context) ([]*store.SandboxRecord, error) {
			<-ctx.Done()
			return nil, fmt.Errorf("store detail: %w", ctx.Err())
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			router, _ := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), withDrainOperation(setDraining))

			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				answered <- postCodeDrain(context.Background(), router, "admin-key", codeDrainBody(t, "abc:e:42"))
			}()
			var rr *httptest.ResponseRecorder
			select {
			case rr = <-answered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the answer")
			}

			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusInternalServerError)
			}
			var body APIError
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rr.Body.String(), err)
			}
			if body.Error != "failed to drain the sandboxes" {
				t.Fatalf("error = %q, want the fixed message", body.Error)
			}
			text, events := logs()
			failures := eventsOf(events, "drain code sandbox groups failed")
			if len(failures) != 1 || !strings.Contains(fmt.Sprint(failures[0]["error"]), "store detail") {
				t.Fatalf("failure lines = %v, want one with the store error", failures)
			}
			if strings.Contains(text, "abc:e:42") {
				t.Fatalf("the log has a group: %s", text)
			}
		})
	}
}

// A request that is not valid gets 400, and no sandbox becomes draining.
func TestDrainCodeSandboxGroupsRefusesInvalidRequests(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)
	tooManyGroups := make([]string, maxCodeDrainGroups+1)
	for i := range tooManyGroups {
		tooManyGroups[i] = "abc:e:42"
	}

	for name, body := range map[string]string{
		"no body":                 ``,
		"not JSON":                `groups`,
		"no groups field":         `{}`,
		"null groups":             `{"groups":null}`,
		"no group":                `{"groups":[]}`,
		"too many groups":         codeDrainBody(t, tooManyGroups...),
		"groups is not a list":    `{"groups":"abc:e:42"}`,
		"a group is not a string": `{"groups":["abc:e:42",42]}`,
		"an empty group":          codeDrainBody(t, "abc:e:42", ""),
		"a group of only dots":    codeDrainBody(t, "abc:e:42", ".."),
		"a group with a space":    codeDrainBody(t, "abc:e:42", "abc e 42"),
		"a group too long":        codeDrainBody(t, "abc:e:42", strings.Repeat("a", 129)),
		"an unknown field":        `{"groups":["abc:e:42"],"force":true}`,
		"a second JSON value":     `{"groups":["abc:e:42"]}{}`,
		"a body over the maximum": `{"groups":["abc:e:42"]` + strings.Repeat(" ", maxCodeDrainBody) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			rr := postCodeDrain(context.Background(), router, "admin-key", body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadRequest)
			}
			assertDraining(t, sandboxStore, false, id)
		})
	}
}

// The largest request, and a request that has a group two times, are accepted.
func TestDrainCodeSandboxGroupsAcceptsTheLargestRequest(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, strings.Repeat("a", 128), runner.URL, 0)
	groups := make([]string, maxCodeDrainGroups)
	for i := range groups {
		groups[i] = strings.Repeat("a", 128)
	}

	rr := postCodeDrain(context.Background(), router, "admin-key", codeDrainBody(t, groups...))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDraining(t, sandboxStore, true, id)
	waitForDrainsOf(t, runner, id)
}

// Only admin and tenant keys can drain.
func TestDrainCodeSandboxGroupsRefusesOtherCallers(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)

	for apiKey, want := range map[string]int{
		"":                http.StatusUnauthorized,
		"unknown-key":     http.StatusUnauthorized,
		"provisioner-key": http.StatusForbidden,
		"scaler-key":      http.StatusForbidden,
		"publisher-key":   http.StatusForbidden,
	} {
		rr := postCodeDrain(context.Background(), router, apiKey, codeDrainBody(t, "abc:e:42"))
		if rr.Code != want {
			t.Fatalf("key %q: got %d body=%s, want %d", apiKey, rr.Code, rr.Body.String(), want)
		}
	}
	assertDraining(t, sandboxStore, false, id)
}

// The handler refuses a role other than admin and tenant by itself, also for
// a request that the auth middleware lets through.
func TestDrainCodeSandboxGroupsHandlerRefusesOtherRoles(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)
	handler := handleDrainCodeSandboxGroups(sandboxStore, drainer, nil)

	for _, role := range []authRole{roleProvisioner, roleScaler, roleVolumePublisher} {
		req := httptest.NewRequest(http.MethodPost, "/code/sandbox-drains", strings.NewReader(codeDrainBody(t, "abc:e:42")))
		req = req.WithContext(withAuthIdentity(req.Context(), authIdentity{Role: role}))
		rr := httptest.NewRecorder()

		handler(rr, req)

		if rr.Code != http.StatusForbidden {
			t.Fatalf("role %s: got %d body=%s, want %d", role, rr.Code, rr.Body.String(), http.StatusForbidden)
		}
	}
	assertDraining(t, sandboxStore, false, id)
}

// A drain request counts toward the requests in progress of its tenant.
func TestDrainCodeSandboxGroupsCountsTowardTheTenantLimit(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	holdFirst := withDrainOperation(func(context.Context) ([]*store.SandboxRecord, error) {
		close(started)
		<-release
		return nil, nil
	})
	cfg := codeDrainGatewayConfig()
	cfg.MaxInflightPerTenant = 1
	router, _ := newCodeDrainTestGateway(t, cfg, holdFirst)
	tenant := mintTenantKey(t, router, `{"name":"owner"}`)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- postCodeDrain(context.Background(), router, tenant.Key.APIKey, codeDrainBody(t, "abc:e:42"))
	}()
	waitClosed(t, "the first drain request to reach the store", started)

	rr := postCodeDrain(context.Background(), router, tenant.Key.APIKey, codeDrainBody(t, "abc:e:42"))
	assertLimitResponse(t, rr, http.StatusTooManyRequests, reasonTenantRequestLimit)

	close(release)
	if rr := <-first; rr.Code != http.StatusAccepted {
		t.Fatalf("first drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
}

// The line of the request has the ids of the sandboxes that became draining.
// No line has a group.
func TestDrainCodeSandboxGroupsLogsTheSandboxIDs(t *testing.T) {
	logs := captureDebugLogs(t)
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore := newCodeDrainTestGateway(t, codeDrainGatewayConfig(), nil)
	first := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)
	second := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.URL, 0)

	rr := postCodeDrain(context.Background(), router, "admin-key", codeDrainBody(t, "abc:e:42"))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("drain: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	waitForDrainsOf(t, runner, first, second)

	text, events := logs()
	requests := eventsOf(events, "request")
	if len(requests) != 1 {
		t.Fatalf("request lines = %v, want one", requests)
	}
	var logged []string
	if ids, ok := requests[0]["sandbox_ids"].([]any); ok {
		for _, id := range ids {
			logged = append(logged, fmt.Sprint(id))
		}
	}
	slices.Sort(logged)
	if want := slices.Sorted(slices.Values([]string{first, second})); !slices.Equal(logged, want) {
		t.Fatalf("sandbox_ids = %v, want %v", logged, want)
	}
	if strings.Contains(text, "abc:e:42") {
		t.Fatalf("the log has a group: %s", text)
	}
}

// The drain route needs the code sandboxes and a drainer.
func TestGatewayServesTheCodeDrainRouteOnlyWithADrainer(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled, withDrainer bool
		want                 int
	}{
		"code sandboxes and a drainer":    {true, true, http.StatusBadRequest},
		"code sandboxes and no drainer":   {true, false, http.StatusNotFound},
		"a drainer and no code sandboxes": {false, true, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			cfg := codeDrainGatewayConfig()
			if !tc.enabled {
				cfg.SandboxKinds = runnerruntime.Kinds{runnerruntime.KindGeneral: {}}
			}
			var options []RouterOption
			if tc.withDrainer {
				options = append(options, WithCodeDrainer(drainer))
			}
			router, err := NewGatewayRouter(sandboxStore, cfg, registry.New(45*time.Second), metrics.NewAPIRecorder(false), NewActivityRecorder(sandboxStore, nil), options...)
			if err != nil {
				t.Fatalf("create gateway router: %v", err)
			}

			// A body with no group gets 400 from the handler, so 404 means no route.
			if rr := postCodeDrain(context.Background(), router, "admin-key", `{}`); rr.Code != tc.want {
				t.Fatalf("got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.want)
			}
		})
	}
}

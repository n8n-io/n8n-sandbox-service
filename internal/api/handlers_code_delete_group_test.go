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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// codeGroupGatewayConfig is the config of a gateway with the keys of each
// role.
func codeGroupGatewayConfig() *config.APIConfig {
	cfg := idleSweepConfig()
	cfg.APIKeys = map[string]struct{}{"admin-key": {}}
	cfg.ProvisionerKeys = map[string]struct{}{"provisioner-key": {}}
	cfg.ScalerKeys = map[string]struct{}{"scaler-key": {}}
	cfg.VolumePublisherKeys = map[string]struct{}{"publisher-key": {}}
	cfg.DefaultMaxSandboxes = 50
	return cfg
}

// newCodeGroupTestGateway returns a gateway with a code drainer, its store
// and its recorder. The routes use the store that wrap returns, if wrap is
// not nil. Make the stand-in runners first, so that the drain jobs end before
// the runners close.
func newCodeGroupTestGateway(t *testing.T, cfg *config.APIConfig, wrap func(store.SandboxStore) store.SandboxStore) (http.Handler, store.SandboxStore, *metrics.APIRecorder) {
	t.Helper()
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	routed := sandboxStore
	if wrap != nil {
		routed = wrap(sandboxStore)
	}
	recorder := metrics.NewAPIRecorder( /* enabled= */ true)
	router, err := NewGatewayRouter(routed, cfg, registry.New(45*time.Second), recorder, NewActivityRecorder(sandboxStore, nil), WithCodeDrainer(drainer))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, sandboxStore, recorder
}

// deleteCodeGroup sends the delete of the group. rawQuery is the query of the
// request, or empty for none.
func deleteCodeGroup(ctx context.Context, router http.Handler, apiKey, group, rawQuery string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/code/sandbox-groups/"+group, nil)
	req.URL.RawQuery = rawQuery
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

// seedGroupedCodeSandbox saves a code sandbox of the tenant in the group, on
// the runner at controlAddr, and returns its id.
func seedGroupedCodeSandbox(t *testing.T, sandboxStore store.SandboxStore, tenantID, group, controlAddr string) string {
	t.Helper()
	return saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{TenantID: tenantID, Group: group, RunnerControlGRPCAddr: controlAddr})
}

// seedDrainingGroupedCodeSandbox is seedGroupedCodeSandbox for a sandbox that
// drains since drainingSince until drainDeadline.
func seedDrainingGroupedCodeSandbox(t *testing.T, sandboxStore store.SandboxStore, tenantID, group, controlAddr string, drainingSince, drainDeadline time.Time) string {
	t.Helper()
	return saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{
		TenantID: tenantID, Group: group, RunnerControlGRPCAddr: controlAddr,
		DrainingSince: drainingSince.Unix(), DrainDeadline: drainDeadline.Unix(),
	})
}

// saveGroupedCodeSandbox saves rec as a running code sandbox with a new id,
// and returns the id.
func saveGroupedCodeSandbox(t *testing.T, sandboxStore store.SandboxStore, rec store.SandboxRecord) string {
	t.Helper()
	now := time.Now().Unix()
	rec.ID = uuid.New().String()
	rec.Status, rec.CreatedAt, rec.LastActiveAt = "running", now, now
	rec.RunnerHTTPBase = "https://127.0.0.1:9"
	rec.Ephemeral, rec.Kind, rec.Name, rec.OptionsHash = true, store.KindCode, "name-"+rec.ID, "h"
	if err := sandboxStore.Create(&rec); err != nil {
		t.Fatalf("seed grouped code sandbox: %v", err)
	}
	return rec.ID
}

// keepDrainOpen answers like the runner of a sandbox that has work: it keeps
// the delete open until the caller goes away.
func keepDrainOpen(ctx context.Context, _ time.Duration) (bool, error) {
	<-ctx.Done()
	return false, status.FromContextError(ctx.Err()).Err()
}

// drainedSandboxIDs returns the ids of the sandboxes that runner got a delete
// with a grace period for, sorted.
func drainedSandboxIDs(runner *drainRunner) []string {
	var ids []string
	for _, drain := range runner.drains() {
		ids = append(ids, drain.sandboxID)
	}
	slices.Sort(ids)
	return ids
}

func waitForDrainsOf(t *testing.T, runner *drainRunner, ids ...string) {
	t.Helper()
	want := slices.Sorted(slices.Values(ids))
	waitFor(t, "the deletes with a grace period", func() bool { return len(runner.drains()) >= len(want) })
	if got := drainedSandboxIDs(runner); !slices.Equal(got, want) {
		t.Fatalf("sandboxes with a drain job = %v, want %v", got, want)
	}
}

type expectedDrainState bool

func assertDraining(t *testing.T, sandboxStore store.SandboxStore, want expectedDrainState, ids ...string) {
	t.Helper()
	for _, id := range ids {
		rec := mustGet(t, sandboxStore, id)
		if rec == nil {
			t.Fatalf("sandbox %s is gone", id)
		}
		if rec.IsDraining() != bool(want) {
			t.Fatalf("sandbox %s draining = %t, want %t", id, rec.IsDraining(), want)
		}
	}
}

func assertGone(t *testing.T, sandboxStore store.SandboxStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if rec := mustGet(t, sandboxStore, id); rec != nil {
			t.Fatalf("sandbox %s is still in the store", id)
		}
	}
}

// With a grace period, the sandboxes of the caller's tenant that have the
// group become draining at the time of the request, with a deadline that is
// the grace period later, and each one gets a delete with that grace period
// on its runner. A sandbox of another group or with no group stays as it is.
// The answer is 202 with no body.
func TestDeleteCodeSandboxGroupWithAGracePeriodMakesTheGroupDraining(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	tenant := mintTenantKey(t, router, `{"name":"owner"}`)
	draining := []string{
		seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.controlAddr),
		seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.controlAddr),
	}
	otherGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:43", runner.controlAddr)
	noGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "", runner.controlAddr)

	before := time.Now().Unix()
	rr := deleteCodeGroup(context.Background(), router, tenant.Key.APIKey, "abc:e:42", "gracePeriodSeconds=90")
	after := time.Now().Unix()

	if rr.Code != http.StatusAccepted || rr.Body.Len() != 0 {
		t.Fatalf("delete: got %d body=%q, want %d and no body", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	for _, id := range draining {
		rec := mustGet(t, sandboxStore, id)
		if rec.DrainingSince < before || rec.DrainingSince > after {
			t.Fatalf("sandbox %s drains since %d, want a time from %d to %d", id, rec.DrainingSince, before, after)
		}
		// The deadline counts from the time of the request rounded up.
		if rec.DrainDeadline < before+90 || rec.DrainDeadline > after+1+90 {
			t.Fatalf("sandbox %s drains until %d, want a time from %d to %d", id, rec.DrainDeadline, before+90, after+1+90)
		}
	}
	assertDraining(t, sandboxStore, false, otherGroup, noGroup)
	waitForDrainsOf(t, runner, draining...)
	for _, drain := range runner.drains() {
		if drain.gracePeriod < 89*time.Second || drain.gracePeriod > 91*time.Second {
			t.Fatalf("grace period on the runner = %s, want the time left until the drain deadline", drain.gracePeriod)
		}
	}
	if deleted := runner.deletes(); len(deleted) != 0 {
		t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
	}
}

// Without a grace period, the sandboxes of the caller's tenant that have the
// group are deleted before the answer, draining ones too. A sandbox of
// another group or with no group stays. The answer is 204 with no body.
func TestDeleteCodeSandboxGroupWithNoGracePeriodDeletesTheGroup(t *testing.T) {
	for name, rawQuery := range map[string]string{
		"no parameter":            "",
		"a grace period of zero":  "gracePeriodSeconds=0",
		"a query with no content": "&",
	} {
		t.Run(name, func(t *testing.T) {
			runner := newDrainRunner(t, keepDrainOpen)
			router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
			tenant := mintTenantKey(t, router, `{"name":"owner"}`)
			now := time.Now()
			ofGroup := []string{
				seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.controlAddr),
				seedDrainingGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:42", runner.controlAddr, now, now.Add(time.Hour)),
			}
			otherGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "abc:e:43", runner.controlAddr)
			noGroup := seedGroupedCodeSandbox(t, sandboxStore, tenant.Tenant.ID, "", runner.controlAddr)

			rr := deleteCodeGroup(context.Background(), router, tenant.Key.APIKey, "abc:e:42", rawQuery)

			if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 {
				t.Fatalf("delete: got %d body=%q, want %d and no body", rr.Code, rr.Body.String(), http.StatusNoContent)
			}
			assertGone(t, sandboxStore, ofGroup...)
			assertDraining(t, sandboxStore, false, otherGroup, noGroup)
			deleted := runner.deletes()
			slices.Sort(deleted)
			if want := slices.Sorted(slices.Values(ofGroup)); !slices.Equal(deleted, want) {
				t.Fatalf("runner deletes with no grace period = %v, want %v", deleted, want)
			}
			if drains := runner.drains(); len(drains) != 0 {
				t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
			}
		})
	}
}

// A group with no sandbox is not an error, with a grace period or without.
func TestDeleteCodeSandboxGroupAcceptsAGroupWithNoSandbox(t *testing.T) {
	router, _, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)

	for rawQuery, want := range map[string]int{
		"":                      http.StatusNoContent,
		"gracePeriodSeconds=60": http.StatusAccepted,
	} {
		if rr := deleteCodeGroup(context.Background(), router, "admin-key", "no-such-group", rawQuery); rr.Code != want {
			t.Fatalf("query %q: got %d body=%s, want %d", rawQuery, rr.Code, rr.Body.String(), want)
		}
	}
}

// The longest group and the longest grace period are accepted.
func TestDeleteCodeSandboxGroupAcceptsTheLargestRequest(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	group := strings.Repeat("a", 128)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, group, runner.controlAddr)

	rr := deleteCodeGroup(context.Background(), router, "admin-key", group, "gracePeriodSeconds=1800")

	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	rec := mustGet(t, sandboxStore, id)
	if left := rec.DrainDeadline - rec.DrainingSince; left < 1800 || left > 1801 {
		t.Fatalf("sandbox drains for %d seconds, want the 1800 of the request", left)
	}
	waitForDrainsOf(t, runner, id)
}

// A delete with a grace period of a group that is draining is accepted. A
// sandbox that is draining keeps its times and gets no new drain job.
func TestDeleteCodeSandboxGroupWithAGracePeriodCanBeRepeated(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	since := time.Now().Add(-time.Minute)
	deadline := since.Add(10 * time.Minute)
	alreadyDraining := seedDrainingGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr, since, deadline)
	current := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	var firstDeadline int64
	for _, rawQuery := range []string{"gracePeriodSeconds=90", "gracePeriodSeconds=30", "gracePeriodSeconds=1800"} {
		rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", rawQuery)
		if rr.Code != http.StatusAccepted {
			t.Fatalf("delete with %s: got %d body=%s, want %d", rawQuery, rr.Code, rr.Body.String(), http.StatusAccepted)
		}
		if firstDeadline == 0 {
			firstDeadline = mustGet(t, sandboxStore, current).DrainDeadline
		}
	}

	if got := mustGet(t, sandboxStore, alreadyDraining); got.DrainingSince != since.Unix() || got.DrainDeadline != deadline.Unix() {
		t.Fatalf("draining sandbox drains since %d until %d, want %d and %d as before", got.DrainingSince, got.DrainDeadline, since.Unix(), deadline.Unix())
	}
	if got := mustGet(t, sandboxStore, current).DrainDeadline; got == 0 || got != firstDeadline {
		t.Fatalf("drain deadline = %d, want %d, the deadline of the first request", got, firstDeadline)
	}
	// The drain job of a later request shows that the three requests started
	// no other job.
	later := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:43", runner.controlAddr)
	deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:43", "gracePeriodSeconds=90")
	waitForDrainsOf(t, runner, current, later)
}

// A delete with no grace period deletes at once a sandbox whose drain job
// waits for its runner.
func TestDeleteCodeSandboxGroupDeletesASandboxThatDrains(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)
	if rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "gracePeriodSeconds=1800"); rr.Code != http.StatusAccepted {
		t.Fatalf("delete with a grace period: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	waitForDrainsOf(t, runner, id)

	rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "")

	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusNoContent)
	}
	assertGone(t, sandboxStore, id)
	if deleted := runner.deletes(); !slices.Equal(deleted, []string{id}) {
		t.Fatalf("runner deletes with no grace period = %v, want [%s]", deleted, id)
	}
}

// A key reaches only the sandboxes of its own tenant. An admin key reaches
// only the sandboxes of the admin tenant.
func TestDeleteCodeSandboxGroupReachesOnlyTheTenantOfTheCaller(t *testing.T) {
	for name, tc := range map[string]struct {
		rawQuery string
		// reached checks the sandboxes that the caller reached.
		reached func(t *testing.T, sandboxStore store.SandboxStore, ids ...string)
	}{
		"with a grace period": {"gracePeriodSeconds=90", func(t *testing.T, sandboxStore store.SandboxStore, ids ...string) {
			t.Helper()
			assertDraining(t, sandboxStore, true, ids...)
		}},
		"with no grace period": {"", assertGone},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newDrainRunner(t, keepDrainOpen)
			router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
			owner := mintTenantKey(t, router, `{"name":"owner"}`)
			other := mintTenantKey(t, router, `{"name":"other"}`)
			ofOwner := seedGroupedCodeSandbox(t, sandboxStore, owner.Tenant.ID, "abc:e:42", runner.controlAddr)
			ofOther := seedGroupedCodeSandbox(t, sandboxStore, other.Tenant.ID, "abc:e:42", runner.controlAddr)
			ofAdmin := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

			for _, step := range []struct {
				caller, apiKey string
				reached        []string
				notReached     []string
			}{
				{"the other tenant", other.Key.APIKey, []string{ofOther}, []string{ofOwner, ofAdmin}},
				{"an admin key", "admin-key", []string{ofOther, ofAdmin}, []string{ofOwner}},
				{"the owner", owner.Key.APIKey, []string{ofOther, ofAdmin, ofOwner}, nil},
			} {
				rr := deleteCodeGroup(context.Background(), router, step.apiKey, "abc:e:42", tc.rawQuery)
				if rr.Code/100 != 2 {
					t.Fatalf("delete of %s: got %d body=%s, want success", step.caller, rr.Code, rr.Body.String())
				}
				tc.reached(t, sandboxStore, step.reached...)
				assertDraining(t, sandboxStore, false, step.notReached...)
			}
		})
	}
}

// A delete with a grace period goes on when the client has left: the
// sandboxes become draining and get their drain job.
func TestDeleteCodeSandboxGroupWithAGracePeriodGoesOnWhenTheClientLeaves(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)
	clientGone, cancel := context.WithCancel(context.Background())
	cancel()

	rr := deleteCodeGroup(clientGone, router, "admin-key", "abc:e:42", "gracePeriodSeconds=90")

	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDraining(t, sandboxStore, true, id)
	waitForDrainsOf(t, runner, id)
}

// groupStoreStandIn is a store whose operations on a group are setDraining
// and listGroup, and whose sandbox lock is lockSandbox. An operation that is
// nil is the one of the store.
type groupStoreStandIn struct {
	store.SandboxStore
	setDraining func(ctx context.Context) ([]*store.SandboxRecord, error)
	listGroup   func() ([]*store.SandboxRecord, error)
	lockSandbox func() (unlock func(), err error)
}

func (s groupStoreStandIn) LockSandbox(ctx context.Context, id string) (unlock func(), err error) {
	if s.lockSandbox == nil {
		return s.SandboxStore.LockSandbox(ctx, id)
	}
	return s.lockSandbox()
}

func (s groupStoreStandIn) SetCodeSandboxGroupsDraining(ctx context.Context, tenantID string, groups []string, drainingSince, drainDeadline int64) ([]*store.SandboxRecord, error) {
	if s.setDraining == nil {
		return s.SandboxStore.SetCodeSandboxGroupsDraining(ctx, tenantID, groups, drainingSince, drainDeadline)
	}
	return s.setDraining(ctx)
}

func (s groupStoreStandIn) ListCodeSandboxesByGroup(tenantID, group string) ([]*store.SandboxRecord, error) {
	if s.listGroup == nil {
		return s.SandboxStore.ListCodeSandboxesByGroup(tenantID, group)
	}
	return s.listGroup()
}

// withGroupOperations returns a store wrapper with the operations of standIn.
func withGroupOperations(standIn groupStoreStandIn) func(store.SandboxStore) store.SandboxStore {
	return func(sandboxStore store.SandboxStore) store.SandboxStore {
		standIn.SandboxStore = sandboxStore
		return standIn
	}
}

// When the store fails, or does not answer in codeDrainStoreTimeout, the
// answer is a 500 with no detail of the store. The log has the detail.
func TestDeleteCodeSandboxGroupFailsWithoutStoreDetails(t *testing.T) {
	shrinkCodeDrainStoreTimeout(t, 50*time.Millisecond)
	storeFails := errors.New("store detail")
	for name, tc := range map[string]struct {
		standIn     groupStoreStandIn
		rawQuery    string
		wantMessage string
		wantLine    string
	}{
		"the store fails a delete with a grace period": {
			standIn: groupStoreStandIn{setDraining: func(context.Context) ([]*store.SandboxRecord, error) {
				return nil, storeFails
			}},
			rawQuery: "gracePeriodSeconds=90", wantMessage: "failed to drain the sandboxes", wantLine: "drain code sandbox group failed",
		},
		"the store does not answer a delete with a grace period": {
			standIn: groupStoreStandIn{setDraining: func(ctx context.Context) ([]*store.SandboxRecord, error) {
				<-ctx.Done()
				return nil, fmt.Errorf("store detail: %w", ctx.Err())
			}},
			rawQuery: "gracePeriodSeconds=90", wantMessage: "failed to drain the sandboxes", wantLine: "drain code sandbox group failed",
		},
		"the store fails the list of a delete with no grace period": {
			standIn: groupStoreStandIn{listGroup: func() ([]*store.SandboxRecord, error) {
				return nil, storeFails
			}},
			rawQuery: "", wantMessage: "failed to list the sandboxes of the group", wantLine: "list code sandboxes of the group failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			router, _, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), withGroupOperations(tc.standIn))

			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				answered <- deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", tc.rawQuery)
			}()
			var rr *httptest.ResponseRecorder
			select {
			case rr = <-answered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the answer")
			}

			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusInternalServerError)
			}
			var body APIError
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rr.Body.String(), err)
			}
			if body.Error != tc.wantMessage {
				t.Fatalf("error = %q, want the fixed message %q", body.Error, tc.wantMessage)
			}
			_, events := logs()
			failures := eventsOf(events, tc.wantLine)
			if len(failures) != 1 || !strings.Contains(fmt.Sprint(failures[0]["error"]), "store detail") {
				t.Fatalf("failure lines = %v, want one with the store error", failures)
			}
		})
	}
}

// When a delete with no grace period fails, the answer has a fixed message:
// a 502 with no detail of the runner, or a 500 with no detail of the store.
// The log has the detail.
func TestDeleteCodeSandboxGroupFailsWithoutDeleteDetails(t *testing.T) {
	for name, tc := range map[string]struct {
		standIn     groupStoreStandIn
		runnerFails error
		wantStatus  int
		wantMessage string
		wantDetail  string
	}{
		"the runner does not delete the sandbox": {
			runnerFails: status.Error(codes.Unavailable, "runner detail"),
			wantStatus:  http.StatusBadGateway, wantMessage: "a runner did not delete one or more sandboxes", wantDetail: "runner detail",
		},
		"the store does not lock the sandbox": {
			standIn: groupStoreStandIn{lockSandbox: func() (func(), error) {
				return nil, errors.New("store detail")
			}},
			wantStatus: http.StatusInternalServerError, wantMessage: "failed to delete the sandboxes of the group", wantDetail: "store detail",
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			runner := newDrainRunner(t, keepDrainOpen)
			if tc.runnerFails != nil {
				runner.fake.failDeletes(tc.runnerFails)
			}
			router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), withGroupOperations(tc.standIn))
			kept := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

			rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "")

			if rr.Code != tc.wantStatus {
				t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.wantStatus)
			}
			var body APIError
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rr.Body.String(), err)
			}
			if body.Error != tc.wantMessage {
				t.Fatalf("error = %q, want the fixed message %q", body.Error, tc.wantMessage)
			}
			assertDraining(t, sandboxStore, false, kept)
			_, events := logs()
			failures := eventsOf(events, "delete code sandbox failed")
			if len(failures) != 1 || !strings.Contains(fmt.Sprint(failures[0]["error"]), tc.wantDetail) {
				t.Fatalf("failure lines = %v, want one with %q", failures, tc.wantDetail)
			}
		})
	}
}

// A delete with no grace period tries each sandbox of the group even when
// one fails. The answer is the failure, and the sandbox that failed stays.
func TestDeleteCodeSandboxGroupTriesEachSandboxWhenOneFails(t *testing.T) {
	logs := captureDebugLogs(t)
	broken := newDrainRunner(t, keepDrainOpen)
	broken.fake.failDeletes(status.Error(codes.Unavailable, "the runner removed nothing"))
	healthy := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	// The store lists the oldest sandbox first, so the delete that fails is
	// the first one.
	now := time.Now()
	kept := saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{TenantID: store.AdminTenantID, Group: "abc:e:42", RunnerControlGRPCAddr: broken.controlAddr})
	deleted := saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{TenantID: store.AdminTenantID, Group: "abc:e:42", RunnerControlGRPCAddr: healthy.controlAddr})
	for id, createdAt := range map[string]int64{kept: now.Add(-time.Minute).Unix(), deleted: now.Unix()} {
		rec := mustGet(t, sandboxStore, id)
		rec.CreatedAt = createdAt
		if err := sandboxStore.Delete(id); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
		if err := sandboxStore.Create(rec); err != nil {
			t.Fatalf("create %s again: %v", id, err)
		}
	}

	rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "")

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadGateway)
	}
	assertGone(t, sandboxStore, deleted)
	assertDraining(t, sandboxStore, false, kept)
	_, events := logs()
	requests := eventsOf(events, "request")
	if len(requests) != 1 || fmt.Sprint(requests[0]["sandbox_ids"]) != fmt.Sprint([]string{deleted}) {
		t.Fatalf("request lines = %v, want one with the sandbox that the request deleted", requests)
	}
}

// A request that is not valid gets 400. No sandbox becomes draining and none
// is deleted.
func TestDeleteCodeSandboxGroupRefusesInvalidRequests(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	type invalidRequest struct{ group, rawQuery string }
	requests := map[string]invalidRequest{
		// The router answers a group of one or two dots itself, with a redirect.
		"a group of only dots": {"...", "gracePeriodSeconds=90"},
		"a group with a space": {"abc%20e%2042", ""},
		"a group too long":     {strings.Repeat("a", 129), ""},
	}
	for name, rawQuery := range invalidGracePeriodQueries {
		requests[name] = invalidRequest{"abc:e:42", rawQuery}
	}
	for name, invalid := range requests {
		t.Run(name, func(t *testing.T) {
			rr := deleteCodeGroup(context.Background(), router, "admin-key", invalid.group, invalid.rawQuery)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusBadRequest)
			}
			assertDraining(t, sandboxStore, false, id)
		})
	}
	if drains, deleted := runner.drains(), runner.deletes(); len(drains) != 0 || len(deleted) != 0 {
		t.Fatalf("runner deletes = %+v and %v, want none", drains, deleted)
	}
}

// Only admin and tenant keys can delete a group.
func TestDeleteCodeSandboxGroupRefusesOtherCallers(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	for apiKey, want := range map[string]int{
		"":                http.StatusUnauthorized,
		"unknown-key":     http.StatusUnauthorized,
		"provisioner-key": http.StatusForbidden,
		"scaler-key":      http.StatusForbidden,
		"publisher-key":   http.StatusForbidden,
	} {
		for _, rawQuery := range []string{"", "gracePeriodSeconds=90"} {
			rr := deleteCodeGroup(context.Background(), router, apiKey, "abc:e:42", rawQuery)
			if rr.Code != want {
				t.Fatalf("key %q, query %q: got %d body=%s, want %d", apiKey, rawQuery, rr.Code, rr.Body.String(), want)
			}
		}
	}
	assertDraining(t, sandboxStore, false, id)
}

// The handler refuses a role other than admin and tenant by itself, also for
// a request that the auth middleware lets through.
func TestDeleteCodeSandboxGroupHandlerRefusesOtherRoles(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)
	handler := handleDeleteCodeSandboxGroup(sandboxStore, registry.New(45*time.Second), codeGroupGatewayConfig(), metrics.NewAPIRecorder(false), drainer)

	for _, role := range []authRole{roleProvisioner, roleScaler, roleVolumePublisher} {
		for _, rawQuery := range []string{"", "gracePeriodSeconds=90"} {
			req := httptest.NewRequest(http.MethodDelete, "/code/sandbox-groups/abc:e:42", nil)
			req.URL.RawQuery = rawQuery
			req.SetPathValue("group", "abc:e:42")
			req = req.WithContext(withAuthIdentity(req.Context(), authIdentity{Role: role}))
			rr := httptest.NewRecorder()

			handler(rr, req)

			if rr.Code != http.StatusForbidden {
				t.Fatalf("role %s, query %q: got %d body=%s, want %d", role, rawQuery, rr.Code, rr.Body.String(), http.StatusForbidden)
			}
		}
	}
	assertDraining(t, sandboxStore, false, id)
}

// The line of the request has the ids of the sandboxes that became draining.
func TestDeleteCodeSandboxGroupLogsTheSandboxIDs(t *testing.T) {
	logs := captureDebugLogs(t)
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	first := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)
	second := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "gracePeriodSeconds=90")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	waitForDrainsOf(t, runner, first, second)

	_, events := logs()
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
}

// Each request counts as one delete operation. It is a success when the
// answer is 204 or 202.
func TestDeleteCodeSandboxGroupCountsADeleteOperation(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, recorder := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	for _, rawQuery := range []string{"gracePeriodSeconds=90", "", "gracePeriodSeconds=soon"} {
		deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", rawQuery)
	}

	if succeeded, failed := recorder.SandboxOpCount(metrics.OpDelete, true), recorder.SandboxOpCount(metrics.OpDelete, false); succeeded != 2 || failed != 1 {
		t.Fatalf("delete operations = %v succeeded and %v failed, want 2 and 1", succeeded, failed)
	}
}

// The gateway serves the route only with the code sandboxes.
func TestGatewayServesTheGroupDeleteOnlyWithCodeSandboxes(t *testing.T) {
	for name, tc := range map[string]struct {
		kinds runnerruntime.Kinds
		want  int
	}{
		"code sandboxes":    {generalAndCodeKinds, http.StatusNoContent},
		"no code sandboxes": {runnerruntime.Kinds{runnerruntime.KindGeneral: {}}, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := codeGroupGatewayConfig()
			cfg.SandboxKinds = tc.kinds
			router, _, _ := newCodeGroupTestGateway(t, cfg, nil)

			if rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", ""); rr.Code != tc.want {
				t.Fatalf("got %d body=%s, want %d", rr.Code, rr.Body.String(), tc.want)
			}
		})
	}
}

// A gateway with no drainer starts no drain job. The drain timeout sweep
// deletes the sandbox at its drain deadline.
func TestDeleteCodeSandboxGroupWithoutADrainerLeavesTheSandboxToTheSweep(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	sandboxStore := newSweepStore(t)
	cfg := codeGroupGatewayConfig()
	reg := registry.New(45 * time.Second)
	router, err := NewGatewayRouter(sandboxStore, cfg, reg, metrics.NewAPIRecorder(false), NewActivityRecorder(sandboxStore, nil))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	id := seedGroupedCodeSandbox(t, sandboxStore, store.AdminTenantID, "abc:e:42", runner.controlAddr)

	rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "gracePeriodSeconds=90")

	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDraining(t, sandboxStore, true, id)
	deadline := time.Unix(mustGet(t, sandboxStore, id).DrainDeadline, 0)
	sweepCodeDrainTimeouts(context.Background(), sandboxStore, reg, cfg, runnerControlTLS(cfg), nil, deadline.Add(-time.Second))
	assertDraining(t, sandboxStore, true, id)
	sweepCodeDrainTimeouts(context.Background(), sandboxStore, reg, cfg, runnerControlTLS(cfg), nil, deadline)
	assertGone(t, sandboxStore, id)
	if drains := runner.drains(); len(drains) != 0 {
		t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
	}
}

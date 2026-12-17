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

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// deleteCodePath sends a DELETE of path. rawQuery is the query of the
// request, or empty for none.
func deleteCodePath(ctx context.Context, router http.Handler, apiKey, path, rawQuery string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodDelete, path, nil)
	req.URL.RawQuery = rawQuery
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

// deleteCodeByID sends the delete of the code sandbox id.
func deleteCodeByID(ctx context.Context, router http.Handler, apiKey, id, rawQuery string) *httptest.ResponseRecorder {
	return deleteCodePath(ctx, router, apiKey, "/code/sandboxes/"+id, rawQuery)
}

// seedCodeSandboxOf saves a code sandbox of the tenant on the runner at
// controlAddr, and returns its id.
func seedCodeSandboxOf(t *testing.T, sandboxStore store.SandboxStore, tenantID, controlAddr string) string {
	t.Helper()
	return saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{TenantID: tenantID, RunnerControlGRPCAddr: controlAddr})
}

// seedDrainingCodeSandboxOf is seedCodeSandboxOf for a sandbox that drains
// since drainingSince until drainDeadline.
func seedDrainingCodeSandboxOf(t *testing.T, sandboxStore store.SandboxStore, tenantID, controlAddr string, drainingSince, drainDeadline time.Time) string {
	t.Helper()
	return saveGroupedCodeSandbox(t, sandboxStore, store.SandboxRecord{
		TenantID: tenantID, RunnerControlGRPCAddr: controlAddr,
		DrainingSince: drainingSince.Unix(), DrainDeadline: drainDeadline.Unix(),
	})
}

// assertDrainsFor checks that the sandbox drains since a time from before to
// after, both in Unix seconds, until gracePeriodSeconds later.
func assertDrainsFor(t *testing.T, rec *store.SandboxRecord, before, after, gracePeriodSeconds int64) {
	t.Helper()
	if rec.DrainingSince < before || rec.DrainingSince > after {
		t.Fatalf("sandbox %s drains since %d, want a time from %d to %d", rec.ID, rec.DrainingSince, before, after)
	}
	// The deadline counts from the time of the request rounded up.
	if rec.DrainDeadline < before+gracePeriodSeconds || rec.DrainDeadline > after+1+gracePeriodSeconds {
		t.Fatalf("sandbox %s drains until %d, want a time from %d to %d", rec.ID, rec.DrainDeadline, before+gracePeriodSeconds, after+1+gracePeriodSeconds)
	}
}

// assertFixedError checks that the answer is status with the fixed message.
func assertFixedError(t *testing.T, rr *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("got %d body=%s, want %d", rr.Code, rr.Body.String(), status)
	}
	var body APIError
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	if body.Error != message {
		t.Fatalf("error = %q, want the fixed message %q", body.Error, message)
	}
}

// With a grace period, the sandbox becomes draining at the time of the
// request, with a deadline that is the grace period later, and it gets a
// delete with that grace period on its runner. Its name is free at once. No
// other sandbox changes. The answer is 202 with no body.
func TestDeleteCodeSandboxByIDWithAGracePeriodMakesTheSandboxDraining(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	tenant := mintTenantKey(t, router, `{"name":"owner"}`)
	id := seedCodeSandboxOf(t, sandboxStore, tenant.Tenant.ID, runner.controlAddr)
	other := seedCodeSandboxOf(t, sandboxStore, tenant.Tenant.ID, runner.controlAddr)
	name := mustGet(t, sandboxStore, id).Name

	before := time.Now().Unix()
	rr := deleteCodeByID(context.Background(), router, tenant.Key.APIKey, id, "gracePeriodSeconds=90")
	after := time.Now().Unix()

	if rr.Code != http.StatusAccepted || rr.Body.Len() != 0 {
		t.Fatalf("delete: got %d body=%q, want %d and no body", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDrainsFor(t, mustGet(t, sandboxStore, id), before, after, 90)
	assertDraining(t, sandboxStore, false, other)
	if current, err := sandboxStore.GetCodeSandboxByName(tenant.Tenant.ID, name); err != nil || current != nil {
		t.Fatalf("sandbox of the name = %+v err=%v, want none: the name is free", current, err)
	}
	waitForDrainsOf(t, runner, id)
	if gracePeriod := runner.drains()[0].gracePeriod; gracePeriod < 89*time.Second || gracePeriod > 91*time.Second {
		t.Fatalf("grace period on the runner = %s, want the time left until the drain deadline", gracePeriod)
	}
	if deleted := runner.deletes(); len(deleted) != 0 {
		t.Fatalf("runner deletes with no grace period = %v, want none", deleted)
	}
}

// Without a grace period, the sandbox is deleted before the answer, also
// when it is draining. The answer is 204 with no body.
func TestDeleteCodeSandboxByIDWithNoGracePeriodDeletesTheSandbox(t *testing.T) {
	for name, rawQuery := range map[string]string{
		"no parameter":            "",
		"a grace period of zero":  "gracePeriodSeconds=0",
		"a query with no content": "&",
	} {
		t.Run(name, func(t *testing.T) {
			runner := newDrainRunner(t, keepDrainOpen)
			router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
			now := time.Now()
			ids := []string{
				seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr),
				seedDrainingCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr, now, now.Add(time.Hour)),
			}

			for _, id := range ids {
				rr := deleteCodeByID(context.Background(), router, "admin-key", id, rawQuery)
				if rr.Code != http.StatusNoContent || rr.Body.Len() != 0 {
					t.Fatalf("delete: got %d body=%q, want %d and no body", rr.Code, rr.Body.String(), http.StatusNoContent)
				}
			}

			assertGone(t, sandboxStore, ids...)
			if deleted := runner.deletes(); !slices.Equal(deleted, ids) {
				t.Fatalf("runner deletes with no grace period = %v, want %v", deleted, ids)
			}
			if drains := runner.drains(); len(drains) != 0 {
				t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
			}
		})
	}
}

// A delete with a grace period of a sandbox that is draining is accepted.
// The sandbox keeps its times and gets no new drain job.
func TestDeleteCodeSandboxByIDWithAGracePeriodCanBeRepeated(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	since := time.Now().Add(-time.Minute)
	deadline := since.Add(10 * time.Minute)
	alreadyDraining := seedDrainingCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr, since, deadline)
	current := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)

	var firstDeadline int64
	for _, rawQuery := range []string{"gracePeriodSeconds=90", "gracePeriodSeconds=30", "gracePeriodSeconds=1800"} {
		for _, id := range []string{alreadyDraining, current} {
			rr := deleteCodeByID(context.Background(), router, "admin-key", id, rawQuery)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("delete of %s with %s: got %d body=%s, want %d", id, rawQuery, rr.Code, rr.Body.String(), http.StatusAccepted)
			}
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
	// The drain job of a later request shows that the six requests started
	// no other job.
	later := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)
	deleteCodeByID(context.Background(), router, "admin-key", later, "gracePeriodSeconds=90")
	waitForDrainsOf(t, runner, current, later)
}

// A tenant key reaches only the sandboxes of its tenant: another sandbox is
// a 404 and does not change. An admin key reaches the sandboxes of each
// tenant.
func TestDeleteCodeSandboxByIDWithAGracePeriodChecksTheAccessOfTheCaller(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	owner := mintTenantKey(t, router, `{"name":"owner"}`)
	other := mintTenantKey(t, router, `{"name":"other"}`)
	ofOwner := seedCodeSandboxOf(t, sandboxStore, owner.Tenant.ID, runner.controlAddr)
	secondOfOwner := seedCodeSandboxOf(t, sandboxStore, owner.Tenant.ID, runner.controlAddr)
	ofAdmin := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)

	for _, refused := range []struct{ caller, apiKey, id string }{
		{"another tenant", other.Key.APIKey, ofOwner},
		{"a tenant, for a sandbox of the admin tenant", owner.Key.APIKey, ofAdmin},
		{"the owner, for an id with no sandbox", owner.Key.APIKey, uuid.New().String()},
		{"an admin key, for an id with no sandbox", "admin-key", uuid.New().String()},
	} {
		rr := deleteCodeByID(context.Background(), router, refused.apiKey, refused.id, "gracePeriodSeconds=90")
		assertFixedError(t, rr, http.StatusNotFound, "sandbox not found")
	}
	assertDraining(t, sandboxStore, false, ofOwner, secondOfOwner, ofAdmin)

	for _, accepted := range []struct{ caller, apiKey, id string }{
		{"the owner", owner.Key.APIKey, ofOwner},
		{"an admin key, for a sandbox of a tenant", "admin-key", secondOfOwner},
		{"an admin key, for a sandbox of the admin tenant", "admin-key", ofAdmin},
	} {
		rr := deleteCodeByID(context.Background(), router, accepted.apiKey, accepted.id, "gracePeriodSeconds=90")
		if rr.Code != http.StatusAccepted {
			t.Fatalf("delete of %s: got %d body=%s, want %d", accepted.caller, rr.Code, rr.Body.String(), http.StatusAccepted)
		}
		assertDraining(t, sandboxStore, true, accepted.id)
	}
	waitForDrainsOf(t, runner, ofOwner, secondOfOwner, ofAdmin)
}

// A request that is not valid gets 400. The sandbox does not become draining
// and is not deleted.
func TestDeleteCodeSandboxByIDRefusesInvalidRequests(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)

	type invalidRequest struct{ id, rawQuery string }
	requests := map[string]invalidRequest{
		"an id that is not a UUID": {"not-a-uuid", "gracePeriodSeconds=90"},
	}
	for name, rawQuery := range invalidGracePeriodQueries {
		requests[name] = invalidRequest{id, rawQuery}
	}
	for name, invalid := range requests {
		t.Run(name, func(t *testing.T) {
			rr := deleteCodeByID(context.Background(), router, "admin-key", invalid.id, invalid.rawQuery)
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

// A delete with a grace period goes on when the client has left: the sandbox
// becomes draining and gets its drain job.
func TestDeleteCodeSandboxByIDWithAGracePeriodGoesOnWhenTheClientLeaves(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, _ := newCodeGroupTestGateway(t, codeGroupGatewayConfig(), nil)
	id := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)
	clientGone, cancel := context.WithCancel(context.Background())
	cancel()

	rr := deleteCodeByID(clientGone, router, "admin-key", id, "gracePeriodSeconds=90")

	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	assertDraining(t, sandboxStore, true, id)
	waitForDrainsOf(t, runner, id)
}

// sandboxDrainStandIn is a store whose read of a code sandbox is read and
// whose write that makes a sandbox draining is setDraining. An operation that
// is nil is the one of the store.
type sandboxDrainStandIn struct {
	store.SandboxStore
	read        func() (*store.SandboxRecord, error)
	setDraining func(ctx context.Context) ([]*store.SandboxRecord, error)
}

func (s sandboxDrainStandIn) GetCodeSandbox(id string) (*store.SandboxRecord, error) {
	if s.read == nil {
		return s.SandboxStore.GetCodeSandbox(id)
	}
	return s.read()
}

func (s sandboxDrainStandIn) SetCodeSandboxDraining(ctx context.Context, id string, drainingSince, drainDeadline int64) ([]*store.SandboxRecord, error) {
	if s.setDraining == nil {
		return s.SandboxStore.SetCodeSandboxDraining(ctx, id, drainingSince, drainDeadline)
	}
	return s.setDraining(ctx)
}

// withSandboxDrainOperations returns a store wrapper with the operations of
// standIn.
func withSandboxDrainOperations(standIn sandboxDrainStandIn) func(store.SandboxStore) store.SandboxStore {
	return func(sandboxStore store.SandboxStore) store.SandboxStore {
		standIn.SandboxStore = sandboxStore
		return standIn
	}
}

// When the store fails, or does not answer in codeDrainStoreTimeout, the
// answer is a 500 with no detail of the store. The log has the detail. The
// request counts no drain.
func TestDeleteCodeSandboxByIDWithAGracePeriodFailsWithoutStoreDetails(t *testing.T) {
	shrinkCodeDrainStoreTimeout(t, 50*time.Millisecond)
	storeFails := errors.New("store detail")
	for name, tc := range map[string]struct {
		standIn     sandboxDrainStandIn
		wantMessage string
		wantLine    string
	}{
		"the store fails the read": {
			standIn: sandboxDrainStandIn{read: func() (*store.SandboxRecord, error) {
				return nil, storeFails
			}},
			wantMessage: "failed to read the sandbox", wantLine: "read code sandbox failed",
		},
		"the store fails the write": {
			standIn: sandboxDrainStandIn{setDraining: func(context.Context) ([]*store.SandboxRecord, error) {
				return []*store.SandboxRecord{{ID: uuid.New().String()}}, storeFails
			}},
			wantMessage: "failed to drain the sandbox", wantLine: "drain code sandbox failed",
		},
		"the store does not answer the write": {
			standIn: sandboxDrainStandIn{setDraining: func(ctx context.Context) ([]*store.SandboxRecord, error) {
				<-ctx.Done()
				return nil, fmt.Errorf("store detail: %w", ctx.Err())
			}},
			wantMessage: "failed to drain the sandbox", wantLine: "drain code sandbox failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			runner := newDrainRunner(t, keepDrainOpen)
			router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, withSandboxDrainOperations(tc.standIn))
			id := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)

			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				answered <- deleteCodeByID(context.Background(), router, "admin-key", id, "gracePeriodSeconds=90")
			}()
			var rr *httptest.ResponseRecorder
			select {
			case rr = <-answered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the answer")
			}

			assertFixedError(t, rr, http.StatusInternalServerError, tc.wantMessage)
			_, events := logs()
			failures := eventsOf(events, tc.wantLine)
			if len(failures) != 1 || !strings.Contains(fmt.Sprint(failures[0]["error"]), "store detail") {
				t.Fatalf("failure lines = %v, want one with the store error", failures)
			}
			if got := mrec.CodeDrainsStartedCount(); got != 0 {
				t.Fatalf("drains started = %v, want 0", got)
			}
			if drains := runner.drains(); len(drains) != 0 {
				t.Fatalf("runner deletes with a grace period = %+v, want none", drains)
			}
		})
	}
}

// The route counts the sandbox that it made draining. A repeated request, a
// sandbox that the caller cannot access and an unknown id add none.
func TestDeleteCodeSandboxByIDCountsTheSandboxThatItMadeDraining(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
	tenant := mintTenantKey(t, router, `{"name":"owner"}`)
	id := seedCodeSandboxOf(t, sandboxStore, store.AdminTenantID, runner.controlAddr)

	for _, request := range []struct {
		apiKey, id string
		want       int
	}{
		{"admin-key", id, http.StatusAccepted},
		{"admin-key", id, http.StatusAccepted},
		{tenant.Key.APIKey, id, http.StatusNotFound},
		{"admin-key", uuid.New().String(), http.StatusNotFound},
	} {
		rr := deleteCodeByID(context.Background(), router, request.apiKey, request.id, "gracePeriodSeconds=90")
		if rr.Code != request.want {
			t.Fatalf("delete of %s: got %d body=%s, want %d", request.id, rr.Code, rr.Body.String(), request.want)
		}
		if got := mrec.CodeDrainsStartedCount(); got != 1 {
			t.Fatalf("drains started = %v, want 1", got)
		}
	}
	if succeeded, failed := mrec.SandboxOpCount(metrics.OpDelete, true), mrec.SandboxOpCount(metrics.OpDelete, false); succeeded != 2 || failed != 2 {
		t.Fatalf("delete operations = %v succeeded and %v failed, want 2 and 2", succeeded, failed)
	}
}

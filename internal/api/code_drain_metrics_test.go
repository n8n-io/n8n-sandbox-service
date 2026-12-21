package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// seedCodeSandboxRecord saves rec as a running code sandbox of the admin
// tenant with a new id, and returns the stored record.
func seedCodeSandboxRecord(t *testing.T, sandboxStore store.SandboxStore, rec store.SandboxRecord) *store.SandboxRecord {
	t.Helper()
	now := time.Now().Unix()
	rec.ID = uuid.New().String()
	rec.Status, rec.CreatedAt, rec.OptionsHash = "running", now, "h"
	rec.TenantID, rec.Ephemeral, rec.Kind = store.AdminTenantID, true, sandboxkind.Code
	if rec.LastActiveAt == 0 {
		rec.LastActiveAt = now
	}
	if rec.Name == "" {
		rec.Name = "name-" + rec.ID
	}
	if rec.RunnerHTTPBase == "" {
		rec.RunnerHTTPBase = "https://127.0.0.1:9"
	}
	if err := sandboxStore.Create(&rec); err != nil {
		t.Fatalf("seed code sandbox: %v", err)
	}
	return mustGet(t, sandboxStore, rec.ID)
}

// drainingUntil returns a record that drains since a minute until
// drainDeadline.
func drainingUntil(drainDeadline time.Time) store.SandboxRecord {
	return store.SandboxRecord{DrainingSince: time.Now().Add(-time.Minute).Unix(), DrainDeadline: drainDeadline.Unix()}
}

// newMeteredCodeGroupGateway returns a gateway whose routes and drainer
// record on one recorder, its store and that recorder. The recorder has the
// gauge of draining code sandboxes. The routes use the store that wrap
// returns, if wrap is not nil. Make the stand-in runners first, so that the
// drain jobs end before the runners close.
func newMeteredCodeGroupGateway(t *testing.T, wrap func(store.SandboxStore) store.SandboxStore) (http.Handler, store.SandboxStore, *metrics.APIRecorder) {
	t.Helper()
	drainer, sandboxStore, _ := newTestCodeDrainer(t)
	mrec := drainer.metrics
	mrec.SetDrainingCodeSandboxes(CountDrainingCodeSandboxes(sandboxStore))
	routed := sandboxStore
	if wrap != nil {
		routed = wrap(sandboxStore)
	}
	router, err := NewGatewayRouter(routed, codeGroupGatewayConfig(), registry.New(45*time.Second), mrec, NewActivityRecorder(sandboxStore, nil), WithCodeDrainer(drainer))
	if err != nil {
		t.Fatalf("create gateway router: %v", err)
	}
	return router, sandboxStore, mrec
}

// drainingGauge scrapes mrec and returns its gauge of draining code sandboxes.
func drainingGauge(t *testing.T, mrec *metrics.APIRecorder) float64 {
	t.Helper()
	families, err := mrec.Registry().Gather()
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	for _, family := range families {
		if family.GetName() == "sandbox_code_sandboxes_draining" {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("the scrape has no gauge of draining code sandboxes")
	return 0
}

// assertDrainEnds fails when the counts of ended drains on mrec are not want.
// A result that want leaves out must have no count.
func assertDrainEnds(t *testing.T, mrec *metrics.APIRecorder, want map[string]float64) {
	t.Helper()
	for _, result := range []string{metrics.CodeDrainResultDrained, metrics.CodeDrainResultTimeout, metrics.CodeDrainResultOther} {
		if got := mrec.CodeDrainsEndedCount(result); got != want[result] {
			t.Fatalf("drains ended with %s = %v, want %v", result, got, want[result])
		}
	}
}

// answerDrainedAfter answers like the runner of a sandbox whose tasks end
// when released is closed.
func answerDrainedAfter(released <-chan struct{}) drainAnswer {
	return func(ctx context.Context, _ time.Duration) (bool, error) {
		select {
		case <-released:
			return true, nil
		case <-ctx.Done():
			return false, status.FromContextError(ctx.Err()).Err()
		}
	}
}

// The route counts the sandboxes that it made draining. A group with no
// sandbox and a repeated request add none.
func TestGroupDeleteCountsTheSandboxesThatItMadeDraining(t *testing.T) {
	runner := newDrainRunner(t, keepDrainOpen)
	router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
	for _, group := range []string{"abc:e:42", "abc:e:42", "abc:e:43"} {
		seedCodeSandboxRecord(t, sandboxStore, store.SandboxRecord{Group: group, RunnerControlGRPCAddr: runner.controlAddr})
	}

	for _, group := range []string{"abc:e:42", "abc:e:42", "abc:e:99"} {
		rr := deleteCodeGroup(context.Background(), router, "admin-key", group, "gracePeriodSeconds=90")
		if rr.Code != http.StatusAccepted {
			t.Fatalf("delete of %s: got %d body=%s, want %d", group, rr.Code, rr.Body.String(), http.StatusAccepted)
		}
		if got := mrec.CodeDrainsStartedCount(); got != 2 {
			t.Fatalf("drains started after the delete of %s = %v, want 2", group, got)
		}
	}
}

// A request that the store fails counts no sandbox, also when the store
// returns records with its error.
func TestGroupDeleteCountsNoSandboxWhenTheStoreFails(t *testing.T) {
	router, _, mrec := newMeteredCodeGroupGateway(t, withGroupOperations(groupStoreStandIn{
		setDraining: func(context.Context) ([]*store.SandboxRecord, error) {
			return []*store.SandboxRecord{{ID: uuid.New().String()}}, errors.New("store failed")
		},
	}))

	rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "gracePeriodSeconds=90")

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusInternalServerError)
	}
	if got := mrec.CodeDrainsStartedCount(); got != 0 {
		t.Fatalf("drains started = %v, want 0", got)
	}
}

// The gauge follows the store. It grows with a delete with a grace period and
// goes down with each delete of a draining sandbox, by a client and by the
// drainer.
func TestDrainingGaugeFollowsTheDrainsAndTheDeletes(t *testing.T) {
	drained := make(chan struct{})
	runner := newDrainRunner(t, answerDrainedAfter(drained))
	router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
	seed := func(group string) string {
		return seedCodeSandboxRecord(t, sandboxStore, store.SandboxRecord{Group: group, RunnerControlGRPCAddr: runner.controlAddr}).ID
	}
	deletedByClient, deletedByDrainer := seed("abc:e:42"), seed("abc:e:42")
	seed("abc:e:43")

	if got := drainingGauge(t, mrec); got != 0 {
		t.Fatalf("gauge before the delete = %v, want 0", got)
	}
	if rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", "gracePeriodSeconds=90"); rr.Code != http.StatusAccepted {
		t.Fatalf("delete with a grace period: got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := drainingGauge(t, mrec); got != 2 {
		t.Fatalf("gauge after the delete with a grace period = %v, want 2", got)
	}

	if rr := deleteCodeSandboxRequest(t, router, "admin-key", "/code/sandboxes/"+deletedByClient); rr.Code != http.StatusNoContent {
		t.Fatalf("delete: got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := drainingGauge(t, mrec); got != 1 {
		t.Fatalf("gauge after the client delete = %v, want 1", got)
	}
	assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 1})

	close(drained)
	waitFor(t, "the drainer to delete its sandbox", func() bool { return mustGet(t, sandboxStore, deletedByDrainer) == nil })
	if got := drainingGauge(t, mrec); got != 0 {
		t.Fatalf("gauge after the delete of the drainer = %v, want 0", got)
	}
	waitFor(t, "the count of the drained sandbox", func() bool {
		return mrec.CodeDrainsEndedCount(metrics.CodeDrainResultDrained) == 1
	})
	assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 1, metrics.CodeDrainResultDrained: 1})
}

// failingCount is a store whose Count fails.
type failingCount struct{ store.SandboxStore }

func (failingCount) Count(store.SandboxFilter) (int64, error) {
	return 7, errors.New("count failed")
}

// The count of draining code sandboxes is 0 when the store fails.
func TestCountDrainingCodeSandboxesIsZeroWhenTheStoreFails(t *testing.T) {
	if got := CountDrainingCodeSandboxes(failingCount{newSweepStore(t)})(); got != 0 {
		t.Fatalf("count = %v, want 0", got)
	}
}

// The drainer counts a sandbox when it deleted its record. The result is
// drained when the runner stopped no task, and timeout when the runner
// removed the sandbox at the end of the grace period. The sweep that runs
// after counts nothing more.
func TestCodeDrainerCountsTheSandboxesThatItDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		drained    bool
		wantResult string
	}{
		"the tasks ended in the grace period": {drained: true, wantResult: metrics.CodeDrainResultDrained},
		"the grace period ended first":        {drained: false, wantResult: metrics.CodeDrainResultTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newDrainRunner(t, answerRemoved(tc.drained))
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			deadline := inAMinute()
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, deadline)

			waitClosed(t, "the job", startJob(drainer, rec))
			sweepCodeDrainTimeouts(context.Background(), sandboxStore, drainer.registry, drainer.config, runnerControlTLS(drainer.config), drainer.metrics, deadline)

			assertDrainEnds(t, drainer.metrics, map[string]float64{tc.wantResult: 1})
		})
	}
}

// A delete that fails counts nothing. The drainer counts the sandbox when a
// later delete works, with the answer of its first runner call.
func TestCodeDrainerCountsNoSandboxWhoseDeleteFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		drained    bool
		wantResult string
	}{
		"the tasks ended in the grace period": {drained: true, wantResult: metrics.CodeDrainResultDrained},
		"the grace period ended first":        {drained: false, wantResult: metrics.CodeDrainResultTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkCodeDrainRetryPause(t, 10*time.Millisecond)
			var deletes sync.WaitGroup
			deletes.Add(2)
			var seen int
			// Each later runner call answers that it stopped no task, as a
			// runner that no longer has the sandbox does.
			runner := newDrainRunner(t, answerRemoved(true), answerRemoved(tc.drained))
			runner.fake.deleteHook = func(context.Context) {
				if seen++; seen <= 2 {
					deletes.Done()
				}
			}
			runner.fake.failDeletes(status.Error(codes.Internal, "delete failed"))
			drainer, sandboxStore, _ := newTestCodeDrainer(t)
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, inAMinute())

			ended := startJob(drainer, rec)
			deletes.Wait()
			assertDrainEnds(t, drainer.metrics, nil)

			runner.fake.failDeletes(nil)
			waitClosed(t, "the job", ended)
			assertDrainEnds(t, drainer.metrics, map[string]float64{tc.wantResult: 1})
		})
	}
}

// The drain timeout sweep counts the sandboxes that it deleted, and no other
// sandbox.
func TestCodeDrainSweepCountsTheSandboxesThatItDeleted(t *testing.T) {
	failing := &fakeSandboxControl{}
	failing.failDeletes(status.Error(codes.Internal, "delete failed"))
	healthyAddr, failingAddr := startFakeRunnerControl(t, &fakeSandboxControl{}), startFakeRunnerControl(t, failing)
	sandboxStore := newSweepStore(t)
	cfg := drainSweepConfig()
	mrec := metrics.NewAPIRecorder(true)

	now := time.Now()
	seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", healthyAddr, now)
	seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", healthyAddr, now)
	seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "delete-fails", failingAddr, now)
	seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "still-draining", healthyAddr, now.Add(time.Second))
	seedCodeSandbox(t, sandboxStore, store.AdminTenantID, "not-draining", healthyAddr, 0)

	sweepCodeDrainTimeouts(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), mrec, now)

	assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultTimeout: 2})
}

// When the runner of a sandbox is gone, the sweep deletes only the record. It
// counts the sandbox when the store deleted the record, and not before.
func TestCodeDrainSweepCountsNoSandboxWhoseRecordStays(t *testing.T) {
	sandboxStore := newSweepStore(t)
	cfg, reg, mrec := drainSweepConfig(), registry.New(45*time.Second), metrics.NewAPIRecorder(true)
	reg.Remove("runner-gone")
	deadline := time.Now()
	gone := drainingUntil(deadline)
	gone.RunnerID = "runner-gone"
	rec := seedCodeSandboxRecord(t, sandboxStore, gone)
	now := deadline.Add(orphanReapBuffer(cfg))

	sweepCodeDrainTimeouts(context.Background(), deleteFailingStore{sandboxStore}, reg, cfg, runnerControlTLS(cfg), mrec, now)
	assertDrainEnds(t, mrec, nil)

	sweepCodeDrainTimeouts(context.Background(), sandboxStore, reg, cfg, runnerControlTLS(cfg), mrec, now)
	if stored := mustGet(t, sandboxStore, rec.ID); stored != nil {
		t.Fatalf("record still present: %+v", stored)
	}
	assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultTimeout: 1})
}

// A delete that is not part of the drain counts a draining sandbox as other,
// and counts no sandbox that is not draining.
func TestDeletesOutsideTheDrainCountADrainingSandboxAsOther(t *testing.T) {
	// seeded returns a record on the runner at controlAddr. The record is
	// draining if draining is true.
	seeded := func(controlAddr string, draining bool) store.SandboxRecord {
		rec := store.SandboxRecord{}
		if draining {
			rec = drainingUntil(time.Now().Add(time.Hour))
		}
		rec.RunnerControlGRPCAddr = controlAddr
		return rec
	}

	t.Run("client delete by id", func(t *testing.T) {
		controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
		router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
		for _, tc := range []struct {
			draining  bool
			wantOther float64
		}{{false, 0}, {true, 1}} {
			rec := seedCodeSandboxRecord(t, sandboxStore, seeded(controlAddr, tc.draining))
			if rr := deleteCodeSandboxRequest(t, router, "admin-key", "/code/sandboxes/"+rec.ID); rr.Code != http.StatusNoContent {
				t.Fatalf("delete: got %d body=%s", rr.Code, rr.Body.String())
			}
			assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: tc.wantOther})
		}
	})

	t.Run("client delete by name", func(t *testing.T) {
		controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
		router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
		for _, draining := range []bool{true, true, false} {
			rec := seeded(controlAddr, draining)
			rec.Name = "scope-1"
			seedCodeSandboxRecord(t, sandboxStore, rec)
		}
		if rr := deleteCodeSandboxRequest(t, router, "admin-key", "/code/sandboxes/names/scope-1"); rr.Code != http.StatusNoContent {
			t.Fatalf("delete: got %d body=%s", rr.Code, rr.Body.String())
		}
		assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 2})
	})

	t.Run("client delete by group with no grace period", func(t *testing.T) {
		controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
		router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, nil)
		for _, draining := range []bool{true, true, false} {
			rec := seeded(controlAddr, draining)
			rec.Group = "abc:e:42"
			seedCodeSandboxRecord(t, sandboxStore, rec)
		}
		if rr := deleteCodeGroup(context.Background(), router, "admin-key", "abc:e:42", ""); rr.Code != http.StatusNoContent {
			t.Fatalf("delete: got %d body=%s", rr.Code, rr.Body.String())
		}
		assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 2})
		if got := mrec.CodeDrainsStartedCount(); got != 0 {
			t.Fatalf("drains started = %v, want 0", got)
		}
	})

	t.Run("idle sweeper", func(t *testing.T) {
		failing := &fakeSandboxControl{}
		failing.failDeletes(status.Error(codes.Internal, "delete failed"))
		controlAddr, failingAddr := startFakeRunnerControl(t, &fakeSandboxControl{}), startFakeRunnerControl(t, failing)
		sandboxStore := newSweepStore(t)
		cfg := idleSweepConfig()
		mrec := metrics.NewAPIRecorder(true)
		now := time.Now()
		idle := idleLongEnoughForTheEphemeralSweep(cfg, now)
		var ids []string
		for _, draining := range []bool{true, false} {
			rec := seeded(controlAddr, draining)
			rec.LastActiveAt = idle
			ids = append(ids, seedCodeSandboxRecord(t, sandboxStore, rec).ID)
		}
		keptRecord := seeded(failingAddr, true)
		keptRecord.LastActiveAt = idle
		kept := seedCodeSandboxRecord(t, sandboxStore, keptRecord)

		NewIdleSweepWorkers(cfg).sweepIdleCodeSandboxes(t.Context(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), mrec, now)

		for _, id := range ids {
			if rec := mustGet(t, sandboxStore, id); rec != nil {
				t.Fatalf("row %s still present after the sweep", id)
			}
		}
		if rec := mustGet(t, sandboxStore, kept.ID); rec == nil {
			t.Fatal("the row whose delete failed is gone")
		}
		assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 1})
	})

	// The create finds the sandbox by its name before it starts to drain,
	// and deletes it after.
	t.Run("create by name that finds the sandbox idle", func(t *testing.T) {
		controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
		sandboxStore := newSweepStore(t)
		cfg, mrec := idleSweepConfig(), metrics.NewAPIRecorder(true)
		now := time.Now()
		idle := idleLongEnoughForTheEphemeralSweep(cfg, now)
		for _, tc := range []struct {
			lastActiveAt int64
			draining     bool
			wantDeleted  bool
			wantOther    float64
		}{
			{idle, false, true, 0},
			{now.Unix(), true, false, 0},
			{idle, true, true, 1},
		} {
			rec := seeded(controlAddr, tc.draining)
			rec.LastActiveAt = tc.lastActiveAt
			found := seedCodeSandboxRecord(t, sandboxStore, rec)
			if _, err := deleteIdleCodeSandbox(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, mrec, found); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if deleted := mustGet(t, sandboxStore, found.ID) == nil; deleted != tc.wantDeleted {
				t.Fatalf("deleted = %v, want %v", deleted, tc.wantDeleted)
			}
			assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: tc.wantOther})
		}
	})

	t.Run("create route when the idle sandbox starts to drain", func(t *testing.T) {
		controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
		router, sandboxStore, mrec := newMeteredCodeGroupGateway(t, func(wrapped store.SandboxStore) store.SandboxStore {
			return drainsOnLock{SandboxStore: wrapped, group: "abc:e:42"}
		})
		idle := idleLongEnoughForTheEphemeralSweep(codeGroupGatewayConfig(), time.Now())
		found := seedCodeSandboxRecord(t, sandboxStore, store.SandboxRecord{Name: "scope-1", Group: "abc:e:42", RunnerControlGRPCAddr: controlAddr, LastActiveAt: idle})

		// The answer does not matter, because the create has no runner for the
		// new sandbox.
		postCreateCodeSandbox(t, router, "admin-key", codeCreateBody)

		if rec := mustGet(t, sandboxStore, found.ID); rec != nil {
			t.Fatalf("record still present: %+v", rec)
		}
		assertDrainEnds(t, mrec, map[string]float64{metrics.CodeDrainResultOther: 1})
	})
}

// drainsOnLock makes the code sandboxes of group draining each time a sandbox
// lock is asked for, like a delete with a grace period that arrives at that
// moment.
type drainsOnLock struct {
	store.SandboxStore
	group string
}

func (s drainsOnLock) LockSandbox(ctx context.Context, id string) (func(), error) {
	now := time.Now()
	if _, err := s.SetCodeSandboxGroupsDraining(ctx, store.AdminTenantID, []string{s.group}, now.Unix(), drainDeadline(now, time.Minute)); err != nil {
		return nil, err
	}
	return s.SandboxStore.LockSandbox(ctx, id)
}

// idleLongEnoughForTheEphemeralSweep returns a time of last activity, in Unix
// seconds, that makes the idle sweeper of cfg delete an ephemeral sandbox at
// now.
func idleLongEnoughForTheEphemeralSweep(cfg *config.APIConfig, now time.Time) int64 {
	return now.Add(-cfg.IdleStopAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
}

// The loop of the drain timeout sweep counts on the recorder that it got.
func TestRunCodeDrainSweepsCountsTheSandboxesThatItDeleted(t *testing.T) {
	controlAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
	sandboxStore := newSweepStore(t)
	shrinkCodeDrainSweepInterval(t, 5*time.Millisecond)
	mrec := metrics.NewAPIRecorder(true)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		RunCodeDrainSweeps(ctx, sandboxStore, registry.New(45*time.Second), drainSweepConfig(), mrec)
	}()
	// Before the interval is restored, so the sweeps never read it meanwhile.
	t.Cleanup(func() {
		cancel()
		<-ended
	})
	seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", controlAddr, time.Now())

	waitFor(t, "the sweep to count the sandbox", func() bool {
		return mrec.CodeDrainsEndedCount(metrics.CodeDrainResultTimeout) == 1
	})
}

// When two deletes of one draining sandbox run at the same time, the one
// that has the sandbox lock counts the sandbox. The other one finds no record
// and counts nothing. So a job and the sweep count one sandbox one time.
func TestTwoDeletesOfOneDrainingSandboxCountItOneTime(t *testing.T) {
	const drainer, lateDrainer, sweep, client = "drainer", "drainer after the grace period", "drain timeout sweep", "client delete"
	resultOf := map[string]string{
		drainer:     metrics.CodeDrainResultDrained,
		lateDrainer: metrics.CodeDrainResultTimeout,
		sweep:       metrics.CodeDrainResultTimeout,
		client:      metrics.CodeDrainResultOther,
	}
	for _, tc := range []struct{ first, second string }{
		{drainer, drainer},
		{drainer, sweep},
		{lateDrainer, sweep},
		{sweep, lateDrainer},
		{sweep, sweep},
		{sweep, client},
		{client, drainer},
	} {
		t.Run(tc.first+" then "+tc.second, func(t *testing.T) {
			inDelete, release := make(chan struct{}), make(chan struct{})
			var firstDelete sync.Once
			// The runner of a late drainer stopped the tasks at the end of
			// the grace period.
			runner := newDrainRunner(t, answerRemoved(tc.first != lateDrainer && tc.second != lateDrainer))
			runner.fake.deleteHook = func(ctx context.Context) {
				firstDelete.Do(func() { close(inDelete) })
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			sandboxStore := &lockCounter{SandboxStore: newSweepStore(t)}
			cfg, reg, mrec := idleSweepConfig(), registry.New(45*time.Second), metrics.NewAPIRecorder(true)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			codeDrainer := NewCodeDrainer(ctx, sandboxStore, reg, cfg, mrec)
			deadline := inAMinute()
			rec := seedDrainingSandbox(t, sandboxStore, runner.controlAddr, deadline)

			runJob := func() { codeDrainer.drainThenDelete(rec) }
			deletes := map[string]func(){
				drainer:     runJob,
				lateDrainer: runJob,
				sweep: func() {
					sweepCodeDrainTimeouts(ctx, sandboxStore, reg, cfg, runnerControlTLS(cfg), mrec, deadline)
				},
				client: func() {
					req := httptest.NewRequest(http.MethodDelete, "/code/sandboxes/"+rec.ID, nil)
					req.SetPathValue("id", rec.ID)
					req = req.WithContext(withAuthIdentity(req.Context(), authIdentity{Role: roleAdmin}))
					handleDeleteCodeSandbox(sandboxStore, reg, cfg, mrec, nil)(httptest.NewRecorder(), req)
				},
			}
			start := func(name string) <-chan struct{} {
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					deletes[name]()
				}()
				return ended
			}

			firstEnded := start(tc.first)
			waitClosed(t, "the first delete to reach the runner", inDelete)
			secondEnded := start(tc.second)
			waitFor(t, "the second delete to ask for the sandbox lock", func() bool { return sandboxStore.locks.Load() == 2 })
			close(release)
			waitClosed(t, "the first delete", firstEnded)
			waitClosed(t, "the second delete", secondEnded)

			if stored := mustGet(t, sandboxStore, rec.ID); stored != nil {
				t.Fatalf("record still present: %+v", stored)
			}
			assertDrainEnds(t, mrec, map[string]float64{resultOf[tc.first]: 1})
		})
	}
}

// The drainer and the sweep work without a recorder, and the route works
// with a recorder that is off.
func TestCodeDrainsWorkWithoutARecorder(t *testing.T) {
	runner := newDrainRunner(t, answerRemoved(true))
	sandboxStore := newSweepStore(t)
	cfg, reg := idleSweepConfig(), registry.New(45*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	drainer := NewCodeDrainer(ctx, sandboxStore, reg, cfg, nil)
	drained := seedCodeSandboxRecord(t, sandboxStore, store.SandboxRecord{Group: "abc:e:42", RunnerControlGRPCAddr: runner.controlAddr})
	timedOutRecord := drainingUntil(time.Now())
	timedOutRecord.RunnerControlGRPCAddr = runner.controlAddr
	timedOut := seedCodeSandboxRecord(t, sandboxStore, timedOutRecord)

	req := httptest.NewRequest(http.MethodDelete, "/code/sandbox-groups/abc:e:42?gracePeriodSeconds=90", nil)
	req.SetPathValue("group", "abc:e:42")
	req = req.WithContext(withAuthIdentity(req.Context(), authIdentity{Role: roleAdmin}))
	rr := httptest.NewRecorder()
	handleDeleteCodeSandboxGroup(sandboxStore, reg, cfg, metrics.NewAPIRecorder(false), drainer)(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("delete: got %d body=%s, want %d", rr.Code, rr.Body.String(), http.StatusAccepted)
	}
	waitFor(t, "the drainer to delete its sandbox", func() bool { return mustGet(t, sandboxStore, drained.ID) == nil })

	sweepCodeDrainTimeouts(ctx, sandboxStore, reg, cfg, runnerControlTLS(cfg), nil, time.Now())
	if rec := mustGet(t, sandboxStore, timedOut.ID); rec != nil {
		t.Fatalf("record past its drain deadline still present: %+v", rec)
	}
}

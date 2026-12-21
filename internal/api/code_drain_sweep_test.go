package api

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// drainSweepConfig returns a config whose idle sweeper is off.
func drainSweepConfig() *config.APIConfig {
	cfg := idleSweepConfig()
	cfg.IdleStopAfter, cfg.IdleDeleteAfter = 0, 0
	return cfg
}

func shrinkCodeDrainSweepInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	prev := codeDrainSweepInterval
	codeDrainSweepInterval = interval
	t.Cleanup(func() { codeDrainSweepInterval = prev })
}

// seedDrainingCodeSandbox saves a code sandbox of the tenant that is draining
// until drainDeadline, and returns its id.
func seedDrainingCodeSandbox(t *testing.T, sandboxStore store.SandboxStore, tenantID, name, controlAddr string, drainDeadline time.Time) string {
	t.Helper()
	id := uuid.New().String()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID:                    id,
		Status:                "running",
		CreatedAt:             drainDeadline.Add(-time.Hour).Unix(),
		LastActiveAt:          drainDeadline.Add(-time.Hour).Unix(),
		RunnerHTTPBase:        "https://127.0.0.1:9",
		RunnerControlGRPCAddr: controlAddr,
		TenantID:              tenantID,
		Ephemeral:             true,
		Kind:                  sandboxkind.Code,
		Name:                  name,
		OptionsHash:           "h",
		DrainingSince:         drainDeadline.Add(-time.Minute).Unix(),
		DrainDeadline:         drainDeadline.Unix(),
	}); err != nil {
		t.Fatalf("seed draining code sandbox: %v", err)
	}
	return id
}

// staleDrainList lists every code sandbox as past its drain deadline, like a
// list that is out of date when the sweep locks a sandbox.
type staleDrainList struct{ store.SandboxStore }

func (s staleDrainList) ListCodeSandboxesPastDrainDeadline(int64) ([]*store.SandboxRecord, error) {
	return s.List(store.KindFilter(sandboxkind.Code))
}

// The sweep deletes a code sandbox whose drain deadline is passed, on its
// runner and in the store. It keeps the others, also when its list is out of
// date.
func TestCodeDrainSweepDeletesOnlySandboxesPastTheirDrainDeadline(t *testing.T) {
	for name, listFrom := range map[string]func(store.SandboxStore) codeDrainSweepStore{
		"list of the store":        func(sandboxStore store.SandboxStore) codeDrainSweepStore { return sandboxStore },
		"list that is out of date": func(sandboxStore store.SandboxStore) codeDrainSweepStore { return staleDrainList{sandboxStore} },
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			addr := startFakeRunnerControl(t, fake)
			sandboxStore := newSweepStore(t)
			cfg := drainSweepConfig()

			now := time.Now()
			timedOut := seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", addr, now)
			stillDraining := seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "still-draining", addr, now.Add(time.Second))
			notDraining := seedCodeSandbox(t, sandboxStore, store.AdminTenantID, "not-draining", addr, 0)

			sweepCodeDrainTimeouts(context.Background(), listFrom(sandboxStore), registry.New(45*time.Second), cfg, runnerControlTLS(cfg), nil, now)

			if _, deleted := fake.calls(); !slices.Equal(deleted, []string{timedOut}) {
				t.Fatalf("runner deletes = %v, want [%s]", deleted, timedOut)
			}
			if rec := mustGet(t, sandboxStore, timedOut); rec != nil {
				t.Fatalf("row of the sandbox past its drain deadline still present: %+v", rec)
			}
			for _, id := range []string{stillDraining, notDraining} {
				if rec := mustGet(t, sandboxStore, id); rec == nil {
					t.Fatalf("row %s deleted, want it kept", id)
				}
			}
		})
	}
}

// lockCounter counts the sandbox locks that the sweep asks for, and fails them
// with err when it is set.
type lockCounter struct {
	store.SandboxStore
	locks atomic.Int32
	err   error
}

func (s *lockCounter) LockSandbox(ctx context.Context, id string) (func(), error) {
	s.locks.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.SandboxStore.LockSandbox(ctx, id)
}

// After a runner does not answer a delete, the sweep leaves the other
// sandboxes of that runner to the next sweep. A delete that fails for another
// reason does not stop them. The sandboxes of the other runners are deleted in
// both cases.
func TestCodeDrainSweepLeavesOnlyARunnerThatDoesNotAnswer(t *testing.T) {
	const sandboxesOfRunner = 3
	for _, tc := range []struct {
		deleteFailure codes.Code
		wantDeletes   int32 // Deletes sent to the failing runner.
	}{
		{deleteFailure: codes.Unavailable, wantDeletes: 1},
		{deleteFailure: codes.DeadlineExceeded, wantDeletes: 1},
		{deleteFailure: codes.Internal, wantDeletes: sandboxesOfRunner},
	} {
		t.Run(tc.deleteFailure.String(), func(t *testing.T) {
			var deletes atomic.Int32
			failing := &fakeSandboxControl{deleteHook: func(context.Context) { deletes.Add(1) }}
			failing.failDeletes(status.Error(tc.deleteFailure, "delete failed"))
			failingAddr := startFakeRunnerControl(t, failing)
			healthyAddr := startFakeRunnerControl(t, &fakeSandboxControl{})
			sandboxStore := newSweepStore(t)
			cfg := drainSweepConfig()

			now := time.Now()
			var onFailing, onHealthy []string
			for range sandboxesOfRunner {
				onFailing = append(onFailing, seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", failingAddr, now))
				onHealthy = append(onHealthy, seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", healthyAddr, now))
			}

			sweepCodeDrainTimeouts(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), nil, now)

			if got := deletes.Load(); got != tc.wantDeletes {
				t.Fatalf("deletes sent to the failing runner = %d, want %d", got, tc.wantDeletes)
			}
			for _, id := range onFailing {
				if rec := mustGet(t, sandboxStore, id); rec == nil {
					t.Fatalf("row %s of the failing runner deleted, want it kept", id)
				}
			}
			for _, id := range onHealthy {
				if rec := mustGet(t, sandboxStore, id); rec != nil {
					t.Fatalf("row %s of the healthy runner still present: %+v", id, rec)
				}
			}
		})
	}
}

// After a sandbox lock fails, the sweep also leaves the other sandboxes of
// that runner to the next sweep.
func TestCodeDrainSweepLeavesARunnerAfterAFailedLock(t *testing.T) {
	addr := startFakeRunnerControl(t, &fakeSandboxControl{})
	sandboxStore := &lockCounter{SandboxStore: newSweepStore(t), err: errors.New("lock failed")}
	cfg := drainSweepConfig()

	now := time.Now()
	for range 3 {
		seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", addr, now)
	}

	sweepCodeDrainTimeouts(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), nil, now)

	if got := sandboxStore.locks.Load(); got != 1 {
		t.Fatalf("sandbox locks asked for = %d, want 1", got)
	}
}

// A sweep whose ctx has ended locks no sandbox, so it deletes none.
func TestCodeDrainSweepStopsWhenCtxEnds(t *testing.T) {
	addr := startFakeRunnerControl(t, &fakeSandboxControl{})
	sandboxStore := &lockCounter{SandboxStore: newSweepStore(t)}
	cfg := drainSweepConfig()

	now := time.Now()
	id := seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", addr, now)

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	sweepCodeDrainTimeouts(ended, sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), nil, now)

	if got := sandboxStore.locks.Load(); got != 0 {
		t.Fatalf("sandbox locks asked for = %d, want 0", got)
	}
	if rec := mustGet(t, sandboxStore, id); rec == nil {
		t.Fatal("row deleted by a sweep whose ctx has ended")
	}
}

// The sweep keeps one delete in progress, whatever the concurrency of the idle
// sweep, so it holds one sandbox lock at a time.
func TestCodeDrainSweepDeletesOneSandboxAtATime(t *testing.T) {
	const candidates = 3

	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	fake := &fakeSandboxControl{deleteHook: func(ctx context.Context) {
		count := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			currentPeak := peak.Load()
			if count <= currentPeak || peak.CompareAndSwap(currentPeak, count) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	sandboxStore := newSweepStore(t)
	cfg := drainSweepConfig()
	cfg.IdleSweepConcurrency = candidates

	now := time.Now()
	// Each sandbox has its own runner, because the sandboxes of one runner are
	// deleted in turn in any case.
	ids := make([]string, candidates)
	for index := range ids {
		ids[index] = seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, "timed-out", startFakeRunnerControl(t, fake), now)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		sweepCodeDrainTimeouts(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), nil, now)
	}()

	waitFor(t, "the first delete", func() bool { return inFlight.Load() > 0 })
	time.Sleep(100 * time.Millisecond) // room for a second delete to arrive if unbounded
	close(release)
	<-done

	if got := peak.Load(); got != 1 {
		t.Fatalf("peak deletes in progress = %d, want 1", got)
	}
	for _, id := range ids {
		if rec := mustGet(t, sandboxStore, id); rec != nil {
			t.Fatalf("row %s still present after the sweep: %+v", id, rec)
		}
	}
}

// The sweeps run when the idle sweeper is off, go on after the first one and
// end with ctx.
func TestRunCodeDrainSweepsWithIdleSweeperOff(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	shrinkCodeDrainSweepInterval(t, 5*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		RunCodeDrainSweeps(ctx, sandboxStore, registry.New(45*time.Second), drainSweepConfig(), nil)
	}()
	// Before the interval is restored, so the sweeps never read it meanwhile.
	t.Cleanup(func() {
		cancel()
		<-ended
	})

	for _, name := range []string{"first", "second"} {
		id := seedDrainingCodeSandbox(t, sandboxStore, store.AdminTenantID, name, addr, time.Now())
		waitFor(t, name+" sandbox to be deleted", func() bool { return mustGet(t, sandboxStore, id) == nil })
	}

	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCodeDrainSweeps did not return after ctx ended")
	}
}

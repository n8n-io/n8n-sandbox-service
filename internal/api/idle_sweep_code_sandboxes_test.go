package api

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

type countingSweepStore struct {
	generalIdleSweepStore
	code, general  int
	releaseGeneral <-chan struct{}
}

func (s *countingSweepStore) ListForIdleCodeDelete(int64, int64) ([]*store.SandboxRecord, error) {
	s.code++
	return nil, nil
}

func (s *countingSweepStore) ListForIdleReapDelete(int64) ([]*store.SandboxRecord, error) {
	s.general++
	if s.releaseGeneral != nil {
		<-s.releaseGeneral
	}
	return nil, nil
}

func (s *countingSweepStore) ListForIdleReapStop(int64, bool) ([]*store.SandboxRecord, error) {
	return nil, nil
}

func TestIdleSweepsShareWorkerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := NewIdleSweepWorkers(&config.APIConfig{IdleSweepConcurrency: 2})
		general := workers.newSweepPool(t.Context(), nil, "delete", 2, nil)
		code := workers.newSweepPool(t.Context(), nil, "code", 1, nil)
		release := make(chan struct{}, 2)
		defer close(release)
		general.schedule(func() { <-release })
		general.schedule(func() { <-release })
		started := make(chan struct{})
		go code.schedule(func() { close(started) })
		synctest.Wait()
		select {
		case <-started:
			t.Fatal("code operation exceeded the shared limit")
		default:
		}
		release <- struct{}{}
		synctest.Wait()
		select {
		case <-started:
			code.wait()
		default:
			t.Fatal("code operation did not use the first available slot")
		}
		release <- struct{}{}
		general.wait()
	})
}

func TestCodeSweepSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg := &config.APIConfig{
			SandboxKinds:          generalAndCodeKinds,
			IdleDeleteAfter:       time.Hour,
			IdleSweepInterval:     10 * time.Second,
			CodeIdleSweepInterval: 17 * time.Second,
		}
		counts := &countingSweepStore{}
		workers := NewIdleSweepWorkers(cfg)
		go workers.RunGeneralIdleSweeps(ctx, counts, nil, cfg, nil)
		go workers.RunCodeIdleSweeps(ctx, counts, nil, cfg, nil, nil)
		// A faster general schedule must not trigger extra code passes.
		time.Sleep(41 * time.Second)
		synctest.Wait()
		if counts.code != 2 || counts.general != 4 {
			t.Fatalf("at 41 s: code=%d general=%d", counts.code, counts.general)
		}
	})
}

func TestCodeSweepDoesNotWaitForGeneralSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		counts := &countingSweepStore{releaseGeneral: release}
		cfg := &config.APIConfig{
			SandboxKinds:          generalAndCodeKinds,
			IdleDeleteAfter:       time.Hour,
			IdleSweepInterval:     time.Second,
			CodeIdleSweepInterval: 15 * time.Second,
		}
		workers := NewIdleSweepWorkers(cfg)
		go workers.RunGeneralIdleSweeps(ctx, counts, nil, cfg, nil)
		go workers.RunCodeIdleSweeps(ctx, counts, nil, cfg, nil, nil)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if counts.general != 1 || counts.code != 2 {
			t.Fatalf("while general sweep blocked: code=%d general=%d", counts.code, counts.general)
		}
	})
}

func TestCodeSweepSkipsGeneralOnlyAPI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg := &config.APIConfig{CodeIdleSweepInterval: time.Second}
		counts := &countingSweepStore{}
		workers := NewIdleSweepWorkers(cfg)
		go workers.RunCodeIdleSweeps(ctx, counts, nil, cfg, nil, nil)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if counts.code != 0 {
			t.Fatalf("general-only API ran %d code sweeps", counts.code)
		}
	})
}

func TestCodeSweepWithoutGeneralCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		counts := &countingSweepStore{}
		cfg := &config.APIConfig{SandboxKinds: generalAndCodeKinds, CodeIdleSweepInterval: 15 * time.Second}
		workers := NewIdleSweepWorkers(cfg)
		go workers.RunGeneralIdleSweeps(ctx, counts, nil, cfg, nil)
		go workers.RunCodeIdleSweeps(ctx, counts, nil, cfg, nil, nil)
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if counts.general != 0 || counts.code != 1 {
			t.Fatalf("with general cleanup off: code=%d general=%d", counts.code, counts.general)
		}
	})
}

func TestCodeIdleSweep(t *testing.T) {
	cfg := idleSweepConfig()
	cfg.IdleStopAfter, cfg.IdleDeleteAfter = 0, 0
	cfg.CodeIdleDeleteSafetyBuffer = 19 * time.Second
	sandboxStore := newSweepStore(t)
	addr := startFakeRunnerControl(t, &fakeSandboxControl{})
	start := time.Now()
	for name, timeout := range map[string]int64{"short": 30000, "long": 120000, "unset": 0} {
		record := &store.SandboxRecord{
			ID: name, Name: name, Status: "running", Kind: sandboxkind.Code, Ephemeral: true,
			TenantID: store.AdminTenantID, RunnerControlGRPCAddr: addr,
			IdleTimeoutMs: timeout, LastActiveAt: start.Unix(),
		}
		if err := sandboxStore.Create(record); err != nil {
			t.Fatal(err)
		}
	}
	short := mustGet(t, sandboxStore, "short")
	if isPastIdleDeleteWindow(short, cfg, start.Unix()+40) || !isPastIdleDeleteWindow(short, cfg, start.Unix()+41) {
		t.Fatal("expected a 30 s window plus 10 s activity lag")
	}
	runSweep(t, sandboxStore, cfg, start.Add(68*time.Second))
	if mustGet(t, sandboxStore, "short") == nil {
		t.Fatal("deleted inside the safety buffer")
	}
	runSweep(t, sandboxStore, cfg, start.Add(69*time.Second))
	if mustGet(t, sandboxStore, "short") != nil || mustGet(t, sandboxStore, "long") == nil || mustGet(t, sandboxStore, "unset") == nil {
		t.Fatal("only the 30 s sandbox should expire")
	}
}

type refreshBeforeLockStore struct {
	store.SandboxStore
	activity *ActivityRecorder
}

func (s *refreshBeforeLockStore) LockSandbox(ctx context.Context, id string) (func(), error) {
	s.activity.write()
	return s.SandboxStore.LockSandbox(ctx, id)
}

func TestCodeSweepRechecksActivityFromAnotherReplica(t *testing.T) {
	cfg := idleSweepConfig()
	sandboxStore := newSweepStore(t)
	addr := startFakeRunnerControl(t, &fakeSandboxControl{})
	now := time.Now()
	record := &store.SandboxRecord{
		ID: "busy", Name: "busy", Status: "running", Kind: sandboxkind.Code, Ephemeral: true,
		TenantID: store.AdminTenantID, RunnerControlGRPCAddr: addr,
		IdleTimeoutMs: 30000, LastActiveAt: now.Add(-time.Minute * 2).Unix(),
	}
	if err := sandboxStore.Create(record); err != nil {
		t.Fatal(err)
	}
	activity := NewActivityRecorder(sandboxStore, cfg)
	activity.now = func() time.Time { return now }
	_, end := activity.trackRequest(record)
	defer end()
	runSweep(t, &refreshBeforeLockStore{sandboxStore, activity}, cfg, now)
	if fresh := mustGet(t, sandboxStore, record.ID); fresh == nil || fresh.LastActiveAt != now.Unix() {
		t.Fatalf("expected the refreshed sandbox, got %+v", fresh)
	}
}

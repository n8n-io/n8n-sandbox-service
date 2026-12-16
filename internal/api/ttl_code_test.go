package api

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
)

type countingSweepStore struct {
	sweeperStore
	code, general int
}

func (s *countingSweepStore) ListForIdleCodeDelete(int64, int64) ([]*store.SandboxRecord, error) {
	s.code++
	return nil, nil
}

func (s *countingSweepStore) ListForIdleReapDelete(int64) ([]*store.SandboxRecord, error) {
	s.general++
	return nil, nil
}

func (s *countingSweepStore) ListForIdleReapStop(int64, bool) ([]*store.SandboxRecord, error) {
	return nil, nil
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
		StartIdleSweeper(ctx, counts, nil, cfg, nil, nil)
		// A faster general schedule must not trigger extra code passes.
		time.Sleep(41 * time.Second)
		synctest.Wait()
		if counts.code != 2 || counts.general != 4 {
			t.Fatalf("at 41 s: code=%d general=%d", counts.code, counts.general)
		}
	})
}

func TestCodeIdleSweep(t *testing.T) {
	cfg := idleSweepConfig()
	cfg.IdleStopAfter, cfg.IdleDeleteAfter = 0, 0
	cfg.CodeIdleDeleteSafetyBuffer = 19 * time.Second
	if !idleSweepEnabled(cfg) {
		t.Fatal("explicit timeouts must work without general idle cleanup")
	}
	sandboxStore := newSweepStore(t)
	addr := startFakeRunnerControl(t, &fakeSandboxControl{})
	start := time.Now()
	for name, timeout := range map[string]int64{"short": 30000, "long": 120000, "unset": 0} {
		record := &store.SandboxRecord{
			ID: name, Name: name, Status: "running", Kind: store.KindCode, Ephemeral: true,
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
		ID: "busy", Name: "busy", Status: "running", Kind: store.KindCode, Ephemeral: true,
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

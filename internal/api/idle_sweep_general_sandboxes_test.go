package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/codetask"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// fakeSandboxControl stands in for a runner's SandboxControl gRPC and records
// which lifecycle calls reached it.
type fakeSandboxControl struct {
	pb.UnimplementedSandboxControlServer
	mu        sync.Mutex
	stopped   []string
	deleted   []string
	deleteErr error
	// create_options_json of every create RPC, in order.
	createOptionsJSON []string
	// Returned by every create RPC when set, after recording it.
	createErr error
	// What the create response reports as applied, given create_options_json. Nil echoes
	// the request, with its volumes attached, as a current runner does.
	applied func(createOptionsJSON string) string
	// Run at the start of the RPC, on the server-side context, when set.
	createHook func(ctx context.Context)
	stopHook   func(ctx context.Context)
	deleteHook func(ctx context.Context)
	// Answers each delete RPC that has a grace period, when set. The fake
	// does not record these RPCs.
	drainHook func(ctx context.Context, req *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error)
	// Every SetCordon value, and the x-api-key and runner id it came with, in order.
	cordonCalls []bool
	cordonKeys  []string
	cordonIDs   []string
	// Returned by every SetCordon RPC when set, after recording it.
	cordonErr error
	// Run at the start of every SetCordon RPC, when set.
	cordonHook func(cordoned bool)
}

func (f *fakeSandboxControl) SetCordon(ctx context.Context, req *pb.SetCordonRequest) (*pb.SetCordonResponse, error) {
	f.mu.Lock()
	hook := f.cordonHook
	f.mu.Unlock()
	if hook != nil {
		hook(req.GetCordoned())
	}
	key := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-api-key")) > 0 {
		key = md.Get("x-api-key")[0]
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cordonCalls = append(f.cordonCalls, req.GetCordoned())
	f.cordonKeys = append(f.cordonKeys, key)
	f.cordonIDs = append(f.cordonIDs, req.GetRunnerId())
	if f.cordonErr != nil {
		return nil, f.cordonErr
	}
	return &pb.SetCordonResponse{Cordoned: req.GetCordoned()}, nil
}

func (f *fakeSandboxControl) CreateSandbox(ctx context.Context, req *pb.CreateSandboxRequest) (*pb.CreateSandboxResponse, error) {
	if f.createHook != nil {
		f.createHook(ctx)
	}
	f.mu.Lock()
	f.createOptionsJSON = append(f.createOptionsJSON, req.GetCreateOptionsJson())
	createErr := f.createErr
	f.mu.Unlock()
	if createErr != nil {
		return nil, createErr
	}
	applied := echoAttached(req.GetCreateOptionsJson())
	if f.applied != nil {
		applied = f.applied(req.GetCreateOptionsJson())
	}
	return &pb.CreateSandboxResponse{ContainerIp: "10.0.0.2", AppliedCreateOptionsJson: applied}, nil
}

// echoAttached returns the echo of a runner that attached every volume of
// createOptionsJSON. Options without volumes are echoed as they are.
func echoAttached(createOptionsJSON string) string {
	options, err := runnerruntime.ParseCreateOptions(createOptionsJSON)
	if err != nil || len(options.Volumes) == 0 {
		return createOptionsJSON
	}
	echo, _ := json.Marshal(options.Applied(nil))
	return string(echo)
}

func (f *fakeSandboxControl) StopSandbox(ctx context.Context, req *pb.StopSandboxRequest) (*pb.StopSandboxResponse, error) {
	if f.stopHook != nil {
		f.stopHook(ctx)
	}
	// A stop that ran out of time did not happen. grpc-go hands the client a
	// reply that arrived before it noticed its own deadline, so an OK here
	// would make a hanging runner's stop count as done.
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, req.GetSandboxId())
	return &pb.StopSandboxResponse{}, nil
}

func (f *fakeSandboxControl) DeleteSandbox(ctx context.Context, req *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error) {
	if f.drainHook != nil && req.GetGracePeriodSeconds() > 0 {
		return f.drainHook(ctx, req)
	}
	if f.deleteHook != nil {
		f.deleteHook(ctx)
	}
	// Like a stop, a delete that ran out of time did not happen.
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.deleted = append(f.deleted, req.GetSandboxId())
	return &pb.DeleteSandboxResponse{}, nil
}

func (f *fakeSandboxControl) failDeletes(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErr = err
}

// creates counts the create RPCs that reached the fake, refused ones included.
func (f *fakeSandboxControl) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.createOptionsJSON)
}

func (f *fakeSandboxControl) calls() (stopped, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopped...), append([]string(nil), f.deleted...)
}

// startFakeRunnerControl serves fake over mTLS from the package PKI, the way a
// runner's control listener does, and returns its host:port.
func startFakeRunnerControl(t *testing.T, fake *fakeSandboxControl) string {
	t.Helper()
	pki := testRunnerPKI()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pki.caPool,
		MinVersion:   tls.VersionTLS12,
	})))
	pb.RegisterSandboxControlServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func idleSweepConfig() *config.APIConfig {
	return withRunnerTLS(&config.APIConfig{
		CodeIdleDeleteSafetyBuffer: 15 * time.Second,

		RunnerAPIKey:           "runner-key",
		IdleStopAfter:          time.Hour,
		IdleDeleteAfter:        24 * time.Hour,
		IdleDeleteSafetyBuffer: time.Minute,
		SandboxKinds:           generalAndCodeKinds,
		CodeMaxConcurrency:     codetask.MaxSandboxConcurrency,
		CodeMaxMemoryMB:        1024,
		CodeMaxIdleTimeout:     time.Hour,
	})
}

func newSweepStore(t *testing.T) store.SandboxStore {
	t.Helper()
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	return sqlite
}

func seedRunningSandbox(t *testing.T, sandboxStore store.SandboxStore, id, controlAddr string, lastActiveAt int64, ephemeral bool) {
	t.Helper()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID:                    id,
		Status:                "running",
		CreatedAt:             lastActiveAt,
		LastActiveAt:          lastActiveAt,
		RunnerHTTPBase:        "https://127.0.0.1:9",
		RunnerControlGRPCAddr: controlAddr,
		TenantID:              store.AdminTenantID,
		Ephemeral:             ephemeral,
		Kind:                  sandboxkind.General,
	}); err != nil {
		t.Fatalf("seed sandbox %s: %v", id, err)
	}
}

func mustGet(t *testing.T, sandboxStore store.SandboxStore, id string) *store.SandboxRecord {
	t.Helper()
	rec, err := sandboxStore.GetAnyKind(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return rec
}

// runSweep runs both passes at the same time for tests.
func runSweep(t *testing.T, sandboxStore store.SandboxStore, cfg *config.APIConfig, now time.Time) {
	t.Helper()
	reg := registry.New(45 * time.Second)
	workers := NewIdleSweepWorkers(cfg)
	workers.sweepIdleCodeSandboxes(t.Context(), sandboxStore, reg, cfg, runnerControlTLS(cfg), nil, now)
	if err := workers.sweepIdleGeneralSandboxes(t.Context(), sandboxStore, reg, cfg, runnerControlTLS(cfg), now); err != nil {
		t.Fatalf("sweep: %v", err)
	}
}

// An ephemeral sandbox that would be stopped for idleness is deleted instead
// and never passes through the stopped state; a regular one still stops.
func TestIdleStopSweepDeletesEphemeralInsteadOfStopping(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	// Past the stop window, twice the activity lag and the delete safety buffer.
	stale := now.Add(-cfg.IdleStopAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const ephemeralID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const regularID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	seedRunningSandbox(t, sandboxStore, ephemeralID, addr, stale, true)
	seedRunningSandbox(t, sandboxStore, regularID, addr, stale, false)

	runSweep(t, sandboxStore, cfg, now)

	stopped, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] != ephemeralID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, ephemeralID)
	}
	if len(stopped) != 1 || stopped[0] != regularID {
		t.Fatalf("runner stops = %v, want [%s]", stopped, regularID)
	}
	if rec := mustGet(t, sandboxStore, ephemeralID); rec != nil {
		t.Fatalf("ephemeral row still present after sweep: %+v", rec)
	}
	if rec := mustGet(t, sandboxStore, regularID); rec == nil || rec.Status != "stopped" {
		t.Fatalf("regular row = %+v, want status stopped", rec)
	}
}

// With idle stop disabled, ephemeral rows are deleted at the idle-delete window
// even though they never become "stopped".
func TestIdleSweepDeletesEphemeralWhenIdleStopDisabled(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleStopAfter = 0

	now := time.Now()
	stale := now.Add(-cfg.IdleDeleteAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const ephemeralID = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	const regularID = "abababab-abab-4bab-8bab-abababababab"
	seedRunningSandbox(t, sandboxStore, ephemeralID, addr, stale, true)
	seedRunningSandbox(t, sandboxStore, regularID, addr, stale, false)

	if !isPastIdleDeleteWindow(mustGet(t, sandboxStore, ephemeralID), cfg, now.Unix()) {
		t.Fatal("request path should refuse the ephemeral sandbox past the delete window")
	}

	runSweep(t, sandboxStore, cfg, now)

	stopped, deleted := fake.calls()
	if len(deleted) != 1 || deleted[0] != ephemeralID {
		t.Fatalf("runner deletes = %v, want [%s]", deleted, ephemeralID)
	}
	if len(stopped) != 0 {
		t.Fatalf("runner stops = %v, want none with idle stop disabled", stopped)
	}
	if rec := mustGet(t, sandboxStore, ephemeralID); rec != nil {
		t.Fatalf("ephemeral row still present after sweep: %+v", rec)
	}
	if rec := mustGet(t, sandboxStore, regularID); rec == nil || rec.Status != "running" {
		t.Fatalf("regular row = %+v, want untouched running row", rec)
	}
}

// The request path refuses an ephemeral sandbox as soon as its stop window and
// the activity lag pass, but the sweeper waits out the lag again and the safety
// buffer before the irreversible delete, so the fence is always up first.
func TestIdleStopSweepHoldsEphemeralInsideSafetyBuffer(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	// Past the fence, short of the delete cutoff.
	lastActive := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	const id = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	seedRunningSandbox(t, sandboxStore, id, addr, lastActive, true)

	if !isPastIdleDeleteWindow(mustGet(t, sandboxStore, id), cfg, now.Unix()) {
		t.Fatal("request path should already refuse the sandbox")
	}

	runSweep(t, sandboxStore, cfg, now)

	if stopped, deleted := fake.calls(); len(stopped) != 0 || len(deleted) != 0 {
		t.Fatalf("runner calls inside buffer: stops=%v deletes=%v, want none", stopped, deleted)
	}
	if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "running" {
		t.Fatalf("row = %+v, want untouched running row", rec)
	}
}

// A sub-second buffer must still keep the delete behind the fence.
func TestIdleStopSweepRoundsSubSecondBufferUp(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleDeleteSafetyBuffer = 500 * time.Millisecond

	now := time.Now()
	// Exactly on the stop cutoff: listed as a stop candidate, but the fence
	// (now > lastActive + stop) is not up yet.
	lastActive := now.Add(-cfg.IdleStopAfter - activityLag(cfg)).Unix()
	const id = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	seedRunningSandbox(t, sandboxStore, id, addr, lastActive, true)

	if isPastIdleDeleteWindow(mustGet(t, sandboxStore, id), cfg, now.Unix()) {
		t.Fatal("precondition: request path should still serve the sandbox")
	}

	runSweep(t, sandboxStore, cfg, now)

	if _, deleted := fake.calls(); len(deleted) != 0 {
		t.Fatalf("runner deletes = %v, want none while the sandbox is still reachable", deleted)
	}
	if rec := mustGet(t, sandboxStore, id); rec == nil {
		t.Fatal("row deleted while the request path still served it")
	}
}

func TestIdleSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int64
	}{
		{0, 0},
		{time.Millisecond, 1},
		{500 * time.Millisecond, 1},
		{time.Second, 1},
		{1500 * time.Millisecond, 2},
		{time.Minute, 60},
		{time.Hour + 500*time.Millisecond, 3601},
		// ParseDuration accepts up to MaxInt64 ns; rounding up must not overflow
		// into a negative cutoff that makes every sandbox look idle.
		{time.Duration(math.MaxInt64), math.MaxInt64/int64(time.Second) + 1},
	}
	for _, tc := range cases {
		if got := idleSeconds(tc.in); got != tc.want {
			t.Errorf("idleSeconds(%s) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The stop sweep counts an orphan as acted only when the store deleted its
// record.
func TestIdleStopSweepCountsNoOrphanWhoseRecordStays(t *testing.T) {
	sandboxStore := newSweepStore(t)
	cfg, reg := idleSweepConfig(), registry.New(45*time.Second)
	reg.Remove("runner-gone")
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	now := time.Now().Add(orphanReapBuffer(cfg))
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	if err := sandboxStore.Create(&store.SandboxRecord{
		ID: id, Status: "running", CreatedAt: stale, LastActiveAt: stale,
		RunnerID: "runner-gone", TenantID: store.AdminTenantID, Kind: sandboxkind.General,
	}); err != nil {
		t.Fatalf("seed sandbox: %v", err)
	}

	stats := NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), deleteFailingStore{sandboxStore}, reg, cfg, runnerControlTLS(cfg), now)
	if stats.acted != 0 {
		t.Fatalf("stats = %+v, want no sandbox acted while the record stays", stats)
	}

	stats = NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), sandboxStore, reg, cfg, runnerControlTLS(cfg), now)
	if stats.acted != 1 || mustGet(t, sandboxStore, id) != nil {
		t.Fatalf("stats = %+v, want the orphan acted and its record gone", stats)
	}
}

// A failed runner delete leaves the row exactly as it was, so the next sweep
// retries; it must not fall through to the stop path either.
func TestIdleStopSweepRetriesEphemeralDeleteAfterRunnerFailure(t *testing.T) {
	fake := &fakeSandboxControl{}
	addr := startFakeRunnerControl(t, fake)
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - 2*activityLag(cfg) - cfg.IdleDeleteSafetyBuffer - time.Second).Unix()
	const id = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	seedRunningSandbox(t, sandboxStore, id, addr, stale, true)

	fake.failDeletes(status.Error(codes.Unavailable, "runner busy"))
	runSweep(t, sandboxStore, cfg, now)

	if stopped, _ := fake.calls(); len(stopped) != 0 {
		t.Fatalf("runner stops after failed delete = %v, want none", stopped)
	}
	if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "running" || !rec.Ephemeral {
		t.Fatalf("row after failed delete = %+v, want unchanged running ephemeral row", rec)
	}

	fake.failDeletes(nil)
	runSweep(t, sandboxStore, cfg, now.Add(cfg.IdleSweepInterval))

	if _, deleted := fake.calls(); len(deleted) != 1 || deleted[0] != id {
		t.Fatalf("runner deletes on retry = %v, want [%s]", deleted, id)
	}
	if rec := mustGet(t, sandboxStore, id); rec != nil {
		t.Fatalf("row still present after retry: %+v", rec)
	}
}

// last_active_at may trail the last request by the activity lag, so no sweep
// acts on a sandbox until its window plus the lag has passed. Deletes wait the
// lag twice: once for the request-path fence, once for a request let through
// just before it to be written.
func TestIdleSweepsWaitOutTheActivityLag(t *testing.T) {
	cfg := idleSweepConfig()
	cases := []struct {
		name      string
		status    string
		ephemeral bool
		idleFor   time.Duration // before the lag
		lags      time.Duration
	}{
		{"stop", "running", false, cfg.IdleStopAfter, 1},
		{"delete", "stopped", false, cfg.IdleDeleteAfter + cfg.IdleDeleteSafetyBuffer, 2},
		{"ephemeral delete", "running", true, cfg.IdleStopAfter + cfg.IdleDeleteSafetyBuffer, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSandboxControl{}
			addr := startFakeRunnerControl(t, fake)
			sandboxStore := newSweepStore(t)
			now := time.Now()
			const id = "9a9a9a9a-9a9a-4a9a-8a9a-9a9a9a9a9a9a"
			lastActive := now.Add(-tc.idleFor-tc.lags*activityLag(cfg)).Unix() + 1
			if err := sandboxStore.Create(&store.SandboxRecord{
				ID: id, Status: tc.status, CreatedAt: lastActive, LastActiveAt: lastActive,
				RunnerHTTPBase: "https://127.0.0.1:9", RunnerControlGRPCAddr: addr,
				TenantID: store.AdminTenantID, Ephemeral: tc.ephemeral,
				Kind: sandboxkind.General,
			}); err != nil {
				t.Fatalf("seed sandbox: %v", err)
			}

			runSweep(t, sandboxStore, cfg, now)
			if stopped, deleted := fake.calls(); len(stopped) != 0 || len(deleted) != 0 {
				t.Fatalf("inside the lag: stops=%v deletes=%v, want none", stopped, deleted)
			}

			runSweep(t, sandboxStore, cfg, now.Add(2*time.Second))
			stopped, deleted := fake.calls()
			if len(stopped)+len(deleted) != 1 {
				t.Fatalf("past the lag: stops=%v deletes=%v, want one call", stopped, deleted)
			}
		})
	}
}

func TestIsPastIdleDeleteWindow(t *testing.T) {
	const now int64 = 1_000_000
	cfg := &config.APIConfig{IdleStopAfter: 100 * time.Second, IdleDeleteAfter: 1000 * time.Second}
	noStop := &config.APIConfig{IdleDeleteAfter: 1000 * time.Second}
	noDelete := &config.APIConfig{IdleStopAfter: 100 * time.Second}
	// Fractional windows round up to whole seconds, never down.
	fractional := &config.APIConfig{IdleStopAfter: 100*time.Second + 500*time.Millisecond, IdleDeleteAfter: 1000*time.Second + 500*time.Millisecond}
	// last_active_at may trail the last request by this much, so the windows
	// count from last_active_at plus the lag.
	lag := idleSeconds(activityLag(cfg))
	shortLag := &config.APIConfig{IdleDeleteAfter: 1000 * time.Second, ActivityWriteInterval: time.Second}

	cases := []struct {
		name         string
		cfg          *config.APIConfig
		ephemeral    bool
		lastActiveAt int64
		want         bool
	}{
		{"regular inside delete window", cfg, false, now - lag - 999, false},
		{"regular past delete window", cfg, false, now - lag - 1001, true},
		{"regular past delete window but inside the activity lag", cfg, false, now - 1001, false},
		{"regular past stop window only", cfg, false, now - lag - 101, false},
		{"ephemeral inside stop window", cfg, true, now - lag - 99, false},
		{"ephemeral past stop window", cfg, true, now - lag - 101, true},
		{"ephemeral past stop window but inside the activity lag", cfg, true, now - 101, false},
		{"ephemeral falls back to delete window when stop disabled", noStop, true, now - lag - 101, false},
		{"ephemeral past delete window when stop disabled", noStop, true, now - lag - 1001, true},
		{"ephemeral past stop window when delete disabled", noDelete, true, now - lag - 101, true},
		{"regular never fenced when delete disabled", noDelete, false, now - 100_000, false},
		{"regular fractional window not fenced at truncated edge", fractional, false, now - lag - 1001, false},
		{"regular fractional window fenced past rounded-up edge", fractional, false, now - lag - 1002, true},
		{"ephemeral fractional window not fenced at truncated edge", fractional, true, now - lag - 101, false},
		{"ephemeral fractional window fenced past rounded-up edge", fractional, true, now - lag - 102, true},
		{"the lag follows the write interval", shortLag, false, now - 2 - 1001, true},
		{"the lag follows the write interval, inside", shortLag, false, now - 2 - 1000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &store.SandboxRecord{Kind: sandboxkind.General, LastActiveAt: tc.lastActiveAt, Ephemeral: tc.ephemeral}
			if got := isPastIdleDeleteWindow(rec, tc.cfg, now); got != tc.want {
				t.Fatalf("isPastIdleDeleteWindow = %v, want %v", got, tc.want)
			}
		})
	}
}

func shrinkRunnerLifecycleBudget(t *testing.T, duration time.Duration) {
	t.Helper()
	prev := runnerLifecycleBudget
	runnerLifecycleBudget = duration
	t.Cleanup(func() { runnerLifecycleBudget = prev })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func staleID(index int) string {
	const hex = "0123456789abcdef"
	character := hex[index%len(hex)]
	return strings.Repeat(string(character), 8) + "-" + strings.Repeat(string(character), 4) + "-4" + strings.Repeat(string(character), 3) + "-8" + strings.Repeat(string(character), 3) + "-" + strings.Repeat(string(character), 12)
}

// Exactly the configured number of runner calls are in flight: no fewer, no more.
func TestIdleStopSweepBoundsConcurrency(t *testing.T) {
	const limit, runners, candidates = 3, 3, 6

	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	fake := &fakeSandboxControl{stopHook: func(ctx context.Context) {
		inFlightCount := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			currentPeak := peak.Load()
			if inFlightCount <= currentPeak || peak.CompareAndSwap(currentPeak, inFlightCount) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	// Several runners, so the per-runner probes can fill the pool.
	var addrs []string
	for range runners {
		addrs = append(addrs, startFakeRunnerControl(t, fake))
	}
	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleSweepConcurrency = limit

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	for index := range candidates {
		seedRunningSandbox(t, sandboxStore, staleID(index), addrs[index%runners], stale, false)
	}

	done := make(chan sweepStats, 1)
	go func() {
		done <- NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), now)
	}()

	waitFor(t, "the pool to fill", func() bool { return inFlight.Load() == limit })
	time.Sleep(100 * time.Millisecond) // room for a fourth call to arrive if unbounded
	if got := peak.Load(); got != limit {
		t.Fatalf("peak in-flight stops = %d, want %d", got, limit)
	}
	close(release)

	stats := <-done
	if stats.candidates != candidates || stats.acted != candidates {
		t.Fatalf("stats = %+v, want %d candidates all acted", stats, candidates)
	}
	if got := peak.Load(); got != limit {
		t.Fatalf("peak in-flight stops after drain = %d, want %d", got, limit)
	}
	for index := range candidates {
		if rec := mustGet(t, sandboxStore, staleID(index)); rec == nil || rec.Status != "stopped" {
			t.Fatalf("row %d = %+v, want stopped", index, rec)
		}
	}
}

// A hanging runner does not hold up the healthy one; its stops are abandoned at
// the deadline and retried next sweep.
func TestIdleStopSweepIsolatesHangingRunner(t *testing.T) {
	shrinkRunnerLifecycleBudget(t, 300*time.Millisecond)

	healthy := &fakeSandboxControl{}
	healthyAddr := startFakeRunnerControl(t, healthy)

	var hang atomic.Bool
	hang.Store(true)
	// Held until the first sweep is over, not until the call's context ends: a
	// stop answered then could still reach a client that has not yet acted on
	// its own deadline, and count as done.
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	hanging := &fakeSandboxControl{stopHook: func(context.Context) {
		if hang.Load() {
			<-release
		}
	}}
	hangingAddr := startFakeRunnerControl(t, hanging)
	t.Cleanup(releaseAll) // before the server stops

	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleSweepConcurrency = 4

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	healthyIDs := []string{staleID(0), staleID(1)}
	hangingIDs := []string{staleID(2), staleID(3)}
	for _, id := range healthyIDs {
		seedRunningSandbox(t, sandboxStore, id, healthyAddr, stale, false)
	}
	for _, id := range hangingIDs {
		seedRunningSandbox(t, sandboxStore, id, hangingAddr, stale, false)
	}

	start := time.Now()
	stats := NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), now)
	if elapsed := time.Since(start); elapsed > 10*runnerLifecycleBudget {
		t.Fatalf("sweep took %s with a %s per-call budget: the hanging runner held the sweep", elapsed, runnerLifecycleBudget)
	}
	if stats.acted != 2 || stats.failed != 2 || stats.skippedUnreachable != 0 {
		t.Fatalf("stats = %+v, want 2 acted, 2 failed (deadline), 0 skipped", stats)
	}
	for _, id := range healthyIDs {
		if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "stopped" {
			t.Fatalf("healthy runner row %s = %+v, want stopped in the same sweep", id, rec)
		}
	}
	for _, id := range hangingIDs {
		if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "running" {
			t.Fatalf("hanging runner row %s = %+v, want left running for retry", id, rec)
		}
	}

	hang.Store(false)
	releaseAll()
	stats = NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), now.Add(cfg.IdleSweepInterval))
	if stats.acted != 2 || stats.failed != 0 {
		t.Fatalf("retry stats = %+v, want the 2 abandoned stops to succeed", stats)
	}
	for _, id := range hangingIDs {
		if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "stopped" {
			t.Fatalf("row %s after retry = %+v, want stopped", id, rec)
		}
	}
}

// An unreachable runner is dialled once per sweep, even with spare workers;
// its other candidates are skipped.
func TestIdleStopSweepSkipsUnreachableRunnerAfterFirstFailure(t *testing.T) {
	healthy := &fakeSandboxControl{}
	healthyAddr := startFakeRunnerControl(t, healthy)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := lis.Addr().String()
	_ = lis.Close()

	sandboxStore := newSweepStore(t)
	cfg := idleSweepConfig()
	cfg.IdleSweepConcurrency = 4

	now := time.Now()
	stale := now.Add(-cfg.IdleStopAfter - activityLag(cfg) - time.Second).Unix()
	deadIDs := []string{staleID(0), staleID(1), staleID(2)}
	for _, id := range deadIDs {
		seedRunningSandbox(t, sandboxStore, id, deadAddr, stale, false)
	}
	healthyID := staleID(3)
	seedRunningSandbox(t, sandboxStore, healthyID, healthyAddr, stale, false)

	stats := NewIdleSweepWorkers(cfg).sweepIdleStopSandboxes(context.Background(), sandboxStore, registry.New(45*time.Second), cfg, runnerControlTLS(cfg), now)
	if stats.failed != 1 || stats.skippedUnreachable != 2 || stats.acted != 1 {
		t.Fatalf("stats = %+v, want 1 failed (the probe), 2 skipped, 1 acted", stats)
	}
	if rec := mustGet(t, sandboxStore, healthyID); rec == nil || rec.Status != "stopped" {
		t.Fatalf("healthy row = %+v, want stopped", rec)
	}
	for _, id := range deadIDs {
		if rec := mustGet(t, sandboxStore, id); rec == nil || rec.Status != "running" {
			t.Fatalf("dead runner row %s = %+v, want left running for retry", id, rec)
		}
	}
	if stopped, _ := healthy.calls(); len(stopped) != 1 || stopped[0] != healthyID {
		t.Fatalf("healthy runner stops = %v, want [%s]", stopped, healthyID)
	}
}

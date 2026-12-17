//go:build integration

package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

func testPostgresConfig(t *testing.T) config.PostgresConfig {
	t.Helper()
	host := os.Getenv("SANDBOX_TEST_POSTGRES_HOST")
	if host == "" {
		t.Skip("SANDBOX_TEST_POSTGRES_HOST not set")
	}
	port := 5432
	if portText := os.Getenv("SANDBOX_TEST_POSTGRES_PORT"); portText != "" {
		parsedPort, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatalf("SANDBOX_TEST_POSTGRES_PORT: %v", err)
		}
		port = parsedPort
	}
	user := os.Getenv("SANDBOX_TEST_POSTGRES_USER")
	if user == "" {
		user = "postgres"
	}
	password := os.Getenv("SANDBOX_TEST_POSTGRES_PASSWORD")
	db := os.Getenv("SANDBOX_TEST_POSTGRES_DB")
	if db == "" {
		db = "postgres"
	}
	sslmode := os.Getenv("SANDBOX_TEST_POSTGRES_SSLMODE")
	if sslmode == "" {
		sslmode = "disable"
	}
	return config.PostgresConfig{
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
		Database: db,
		SSLMode:  sslmode,
	}
}

func openTestPostgresStore(t *testing.T) *PostgresStore {
	t.Helper()
	postgres, err := NewPostgres(testPostgresConfig(t))
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = postgres.Close() })
	return postgres
}

// Rows from before the code sandbox columns existed read back as general-kind
// sandboxes without a name, a group or lifetime settings. Runs in its own
// database, since it changes the schema.
func TestPostgresCodeSandboxColumnsMigrationBackfillsDefaults(t *testing.T) {
	cfg := testPostgresConfig(t)
	admin, err := sql.Open("pgx", cfg.DSN())
	if err != nil {
		t.Fatalf("open admin conn: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	cfg.Database = "migration_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := admin.Exec(`CREATE DATABASE ` + cfg.Database); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + cfg.Database + ` WITH (FORCE)`) })

	postgres, err := NewPostgres(cfg)
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	// Roll the schema back to before the columns and plant a row there.
	if _, err := postgres.db.Exec(`DROP INDEX ` + codeNameIndex + `, sandboxes_group_idx, sandboxes_drain_deadline_idx;
		ALTER TABLE sandboxes DROP COLUMN kind, DROP COLUMN name, DROP COLUMN group_key, DROP COLUMN options_hash,
			DROP COLUMN idle_timeout_ms, DROP COLUMN max_age_ms, DROP COLUMN draining_since, DROP COLUMN drain_deadline`); err != nil {
		t.Fatalf("roll back schema: %v", err)
	}
	if _, err := postgres.db.Exec(`INSERT INTO sandboxes (id, status, created_at, last_active_at, rootfs_path, socket_path, container_ip)
		VALUES ('legacy', 'running', 1, 2, '', '', '')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := postgres.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	postgres, err = NewPostgres(cfg)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = postgres.Close() })
	got, err := postgres.GetAnyKind("legacy")
	if err != nil || got == nil {
		t.Fatalf("get legacy row: got=%v err=%v", got, err)
	}
	if got.Kind != sandboxkind.General || got.Name != "" || got.Group != "" || got.OptionsHash != "" ||
		got.IdleTimeoutMs != 0 || got.MaxAgeMs != 0 || got.DrainingSince != 0 || got.DrainDeadline != 0 {
		t.Fatalf("legacy row: %+v, want general kind and zero code sandbox fields", got)
	}
	// The migration also brings back the name index and the kind check.
	testCodeSandboxNames(t, postgres, uuid.New().String(), uuid.New().String())
}

func TestPostgresStoreCRUD(t *testing.T) {
	postgres := openTestPostgresStore(t)

	rec := &SandboxRecord{
		ID:                    "pg-sandbox-1",
		Status:                "running",
		CreatedAt:             1,
		LastActiveAt:          2,
		ContainerIP:           "172.30.0.2",
		DaemonPort:            8081,
		RunnerID:              "r1",
		RunnerHTTPBase:        "http://runner:8080",
		RunnerControlGRPCAddr: "runner:9091",
		Kind:                  sandboxkind.General,
	}
	if err := postgres.Create(rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = postgres.Delete(rec.ID) })

	got, err := postgres.GetAnyKind(rec.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil || got.ContainerIP != rec.ContainerIP {
		t.Fatalf("unexpected record: %+v", got)
	}

	// Running and idle: a stop candidate. Other tests share the database, so
	// look for this row rather than counting.
	rows, err := postgres.ListForIdleReapStop(9999999999, false)
	if err != nil {
		t.Fatalf("list stop: %v", err)
	}
	if !containsSandbox(rows, rec.ID) {
		t.Fatalf("stop candidates %v, want %s", sandboxIDs(rows), rec.ID)
	}

	if err := postgres.UpdateStatus(rec.ID, "stopped"); err != nil {
		t.Fatalf("update status: %v", err)
	}
	got, err = postgres.GetAnyKind(rec.ID)
	if err != nil || got == nil || got.Status != "stopped" {
		t.Fatalf("after stop: %+v err=%v, want stopped", got, err)
	}

	// Stopped: no longer a stop candidate, now a delete candidate.
	rows, err = postgres.ListForIdleReapStop(9999999999, false)
	if err != nil {
		t.Fatalf("list stop: %v", err)
	}
	if containsSandbox(rows, rec.ID) {
		t.Fatalf("stopped sandbox %s is still a stop candidate", rec.ID)
	}
	rows, err = postgres.ListForIdleReapDelete(9999999999)
	if err != nil {
		t.Fatalf("list delete: %v", err)
	}
	if !containsSandbox(rows, rec.ID) {
		t.Fatalf("delete candidates %v, want %s", sandboxIDs(rows), rec.ID)
	}
}

func sandboxIDs(rows []*SandboxRecord) []string {
	ids := make([]string, len(rows))
	for index, record := range rows {
		ids[index] = record.ID
	}
	return ids
}

func containsSandbox(rows []*SandboxRecord, id string) bool {
	return slices.Contains(sandboxIDs(rows), id)
}

func TestPostgresListForIdleCodeDelete(t *testing.T) {
	testListForIdleCodeDelete(t, openTestPostgresStore(t), uuid.New().String())
}

func TestPostgresRecordActivity(t *testing.T) {
	testRecordActivity(t, openTestPostgresStore(t), "pg-activity-"+uuid.New().String())
}

// Every API pod writes its own batch, so batches that share sandboxes run at
// the same time and must neither deadlock nor move a row back.
func TestPostgresRecordActivityConcurrentBatches(t *testing.T) {
	postgres := openTestPostgresStore(t)
	prefix := "pg-batch-" + uuid.New().String()
	ids := make([]string, 50)
	for index := range ids {
		ids[index] = prefix + "-" + strconv.Itoa(index)
		if err := postgres.Create(&SandboxRecord{Kind: sandboxkind.General, ID: ids[index], Status: "running", CreatedAt: 1, LastActiveAt: 1}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = postgres.Delete(ids[index]) })
	}

	const pods, rounds = 4, 25
	errs := make(chan error, pods)
	var wg sync.WaitGroup
	for pod := range pods {
		wg.Go(func() {
			for round := range rounds {
				batch := make(map[string]int64, len(ids))
				for _, id := range ids {
					batch[id] = int64(1000 + round*pods + pod)
				}
				if err := postgres.RecordActivity(context.Background(), batch); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("record activity: %v", err)
	}
	const newest = 1000 + (rounds-1)*pods + pods - 1
	for _, id := range ids {
		if got, err := postgres.GetAnyKind(id); err != nil || got == nil || got.LastActiveAt != newest {
			t.Fatalf("%s: %+v err=%v, want last_active_at %d", id, got, err, newest)
		}
	}
}

func TestPostgresCodeSandboxNames(t *testing.T) {
	testCodeSandboxNames(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

func TestPostgresCodeSandboxCounts(t *testing.T) {
	testCodeSandboxCounts(t, openTestPostgresStore(t))
}

func TestPostgresListCodeSandboxesByGroup(t *testing.T) {
	testListCodeSandboxesByGroup(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

func TestPostgresSetCodeSandboxGroupsDraining(t *testing.T) {
	testSetCodeSandboxGroupsDraining(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

func TestPostgresSetCodeSandboxDraining(t *testing.T) {
	testSetCodeSandboxDraining(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

// API pods can make one sandbox draining at the same time. No call must
// fail, and only one call makes the sandbox draining.
func TestPostgresSetCodeSandboxDrainingConcurrentCalls(t *testing.T) {
	postgres := openTestPostgresStore(t)
	tenantID := uuid.New().String()
	if err := postgres.CreateTenant(&Tenant{ID: tenantID, Name: "t", CreatedAt: 1}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = postgres.DeleteTenant(tenantID) })

	const pods, rounds = 4, 50
	for round := range rounds {
		id := tenantID + "-" + strconv.Itoa(round)
		if err := postgres.Create(&SandboxRecord{
			Kind: sandboxkind.Code, ID: id, Status: "running", CreatedAt: 1, LastActiveAt: 1,
			TenantID: tenantID, Name: "n" + strconv.Itoa(round),
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = postgres.Delete(id) })

		madeDrainingByPod := make([][]*SandboxRecord, pods)
		errs := make(chan error, pods)
		var wg sync.WaitGroup
		for pod := range pods {
			wg.Go(func() {
				recs, err := postgres.SetCodeSandboxDraining(context.Background(), id, int64(1+pod), int64(101+pod))
				if err != nil {
					errs <- err
				}
				madeDrainingByPod[pod] = recs
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: %v", round, err)
		}
		if madeDraining := slices.Concat(madeDrainingByPod...); len(madeDraining) != 1 || madeDraining[0].ID != id {
			t.Fatalf("round %d: calls made %v draining, want %s one time", round, madeDraining, id)
		}
	}
}

func TestPostgresSetCodeSandboxDrainingByName(t *testing.T) {
	testSetCodeSandboxDrainingByName(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

// API pods can make the sandbox of one name draining at the same time. No
// call must fail, and only one call makes the sandbox draining.
func TestPostgresSetCodeSandboxDrainingByNameConcurrentCalls(t *testing.T) {
	postgres := openTestPostgresStore(t)
	tenantID := uuid.New().String()
	if err := postgres.CreateTenant(&Tenant{ID: tenantID, Name: "t", CreatedAt: 1}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = postgres.DeleteTenant(tenantID) })

	const pods, rounds = 4, 50
	for round := range rounds {
		id := tenantID + "-" + strconv.Itoa(round)
		// Each round uses the same name, which the round before made free.
		if err := postgres.Create(&SandboxRecord{
			Kind: sandboxkind.Code, ID: id, Status: "running", CreatedAt: 1, LastActiveAt: 1,
			TenantID: tenantID, Name: "n",
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = postgres.Delete(id) })

		madeDrainingByPod := make([][]*SandboxRecord, pods)
		errs := make(chan error, pods)
		var wg sync.WaitGroup
		for pod := range pods {
			wg.Go(func() {
				recs, err := postgres.SetCodeSandboxDrainingByName(context.Background(), tenantID, "n", int64(1+pod), int64(101+pod))
				if err != nil {
					errs <- err
				}
				madeDrainingByPod[pod] = recs
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: %v", round, err)
		}
		if madeDraining := slices.Concat(madeDrainingByPod...); len(madeDraining) != 1 || madeDraining[0].ID != id {
			t.Fatalf("round %d: calls made %v draining, want %s one time", round, madeDraining, id)
		}
	}
}

func TestPostgresListCodeSandboxesPastDrainDeadline(t *testing.T) {
	testListCodeSandboxesPastDrainDeadline(t, openTestPostgresStore(t), "pg-draining-"+uuid.New().String())
}

// API pods can set the same groups draining at the same time, while they
// write their activity batches. No statement must deadlock, and only one
// call makes each sandbox draining.
func TestPostgresSetCodeSandboxGroupsDrainingConcurrentCalls(t *testing.T) {
	testConcurrentSetCodeSandboxGroupsDraining(t, openTestPostgresStore(t), true)
}

// The store asks for READ COMMITTED itself, so no call fails when the default
// isolation of the server is REPEATABLE READ. RecordActivity does not ask for
// it, so this test writes no activity.
func TestPostgresSetCodeSandboxGroupsDrainingUnderRepeatableRead(t *testing.T) {
	cfg := testPostgresConfig(t)
	admin, err := sql.Open("pgx", cfg.DSN())
	if err != nil {
		t.Fatalf("open admin conn: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	cfg.Database = "repeatable_read_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := admin.Exec(`CREATE DATABASE ` + cfg.Database); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + cfg.Database + ` WITH (FORCE)`) })
	if _, err := admin.Exec(`ALTER DATABASE ` + cfg.Database + ` SET default_transaction_isolation = 'repeatable read'`); err != nil {
		t.Fatalf("set the default isolation: %v", err)
	}
	postgres, err := NewPostgres(cfg)
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = postgres.Close() })
	testConcurrentSetCodeSandboxGroupsDraining(t, postgres, false)
}

func testConcurrentSetCodeSandboxGroupsDraining(t *testing.T, postgres *PostgresStore, withActivity bool) {
	t.Helper()
	tenantID := uuid.New().String()
	if err := postgres.CreateTenant(&Tenant{ID: tenantID, Name: "t", CreatedAt: 1}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = postgres.DeleteTenant(tenantID) })

	// The groups alternate, so the order of the ids is not the order of the
	// group index.
	groups := []string{"g0", "g1"}
	ids := make([]string, 200)
	for index := range ids {
		ids[index] = tenantID + "-" + strconv.Itoa(index)
		if err := postgres.Create(&SandboxRecord{
			Kind: sandboxkind.Code, ID: ids[index], Status: "running", CreatedAt: 1, LastActiveAt: 1,
			TenantID: tenantID, Name: "n" + strconv.Itoa(index), Group: groups[index%len(groups)],
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = postgres.Delete(ids[index]) })
	}
	slices.Sort(ids)

	const pods, rounds = 4, 100
	for round := range rounds {
		madeDrainingByPod := make([][]*SandboxRecord, pods)
		errs := make(chan error, 2*pods)
		var wg sync.WaitGroup
		for pod := range pods {
			wg.Go(func() {
				recs, err := postgres.SetCodeSandboxGroupsDraining(context.Background(), tenantID, groups, int64(1+pod), int64(101+pod))
				if err != nil {
					errs <- err
				}
				madeDrainingByPod[pod] = recs
			})
			if !withActivity {
				continue
			}
			wg.Go(func() {
				batch := make(map[string]int64, len(ids))
				for _, id := range ids {
					batch[id] = int64(1000 + round)
				}
				if err := postgres.RecordActivity(context.Background(), batch); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: %v", round, err)
		}

		var madeDraining []string
		for pod, recs := range madeDrainingByPod {
			for _, rec := range recs {
				if rec.DrainingSince != int64(1+pod) || rec.DrainDeadline != int64(101+pod) {
					t.Fatalf("round %d: pod %d got %s with draining_since %d and drain_deadline %d", round, pod, rec.ID, rec.DrainingSince, rec.DrainDeadline)
				}
				madeDraining = append(madeDraining, rec.ID)
			}
		}
		slices.Sort(madeDraining)
		if !slices.Equal(madeDraining, ids) {
			t.Fatalf("round %d: %d sandboxes made draining, want each of the %d once", round, len(madeDraining), len(ids))
		}

		if _, err := postgres.db.Exec(`UPDATE sandboxes SET draining_since = 0, drain_deadline = 0 WHERE tenant_id = $1`, tenantID); err != nil {
			t.Fatalf("round %d: reset: %v", round, err)
		}
	}
}

func TestPostgresKindScoping(t *testing.T) {
	testKindScoping(t, openTestPostgresStore(t), uuid.New().String(), uuid.New().String())
}

func TestPostgresUpdateTenantLimits(t *testing.T) {
	testUpdateTenantLimits(t, openTestPostgresStore(t), uuid.New().String())
}

func TestPostgresCreateEnforcesTenantQuota(t *testing.T) {
	testCreateEnforcesTenantQuota(t, openTestPostgresStore(t), uuid.New().String())
}

// Two stores on one database stand in for two API pods.
func TestPostgresConcurrentCreatesStopAtTenantQuota(t *testing.T) {
	stores := []SandboxStore{openTestPostgresStore(t), openTestPostgresStore(t)}
	testConcurrentCreatesStopAtTenantQuota(t, stores, uuid.New().String())
}

func TestPostgresSandboxLockKeepsStoreUsableAndReleasesAfterCancellation(t *testing.T) {
	postgres := openTestPostgresStore(t)
	postgres.db.SetMaxOpenConns(1)

	unlock, err := postgres.LockSandbox(context.Background(), "shared-sandbox")
	if err != nil {
		t.Fatalf("lock sandbox: %v", err)
	}
	var unlockOnce sync.Once
	release := func() { unlockOnce.Do(unlock) }
	defer release()

	countDone := make(chan error, 1)
	go func() {
		_, err := postgres.Count(KindFilter(sandboxkind.All()...))
		countDone <- err
	}()
	select {
	case err := <-countDone:
		if err != nil {
			t.Fatalf("count while sandbox locked: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("store query blocked by sandbox lock")
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	waitUnlock, err := postgres.LockSandbox(waitCtx, "shared-sandbox")
	if waitUnlock != nil {
		waitUnlock()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended lock error = %v, want context deadline exceeded", err)
	}

	release()
	unlock, err = postgres.LockSandbox(context.Background(), "shared-sandbox")
	if err != nil {
		t.Fatalf("reacquire sandbox lock: %v", err)
	}
	unlock()
}

func TestTryRunExcludesOnlySameSweep(t *testing.T) {
	postgres := openTestPostgresStore(t)
	ctx := t.Context()

	generalRan, err := TryRun(ctx, postgres.DB(), GeneralIdleSweepLock, func() error {
		codeRan, err := TryRun(ctx, postgres.DB(), CodeIdleSweepLock, func() error {
			for _, key := range []SweepLockKey{GeneralIdleSweepLock, CodeIdleSweepLock} {
				ran, err := TryRun(ctx, postgres.DB(), key, func() error {
					t.Fatalf("second sweep ran with held key %d", key)
					return nil
				})
				if err != nil || ran {
					t.Fatalf("TryRun with held key %d: ran %v err %v", key, ran, err)
				}
			}
			return nil
		})
		if err != nil || !codeRan {
			t.Fatalf("code sweep during general sweep: ran %v err %v", codeRan, err)
		}
		return nil
	})
	if err != nil || !generalRan {
		t.Fatalf("general sweep: ran %v err %v", generalRan, err)
	}
}

func TestTryRunReleasesAfterFnReturns(t *testing.T) {
	postgres := openTestPostgresStore(t)
	ctx := context.Background()

	ran, err := TryRun(ctx, postgres.DB(), GeneralIdleSweepLock, func() error { return nil })
	if err != nil || !ran {
		t.Fatalf("first TryRun = ran %v err %v", ran, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ran, err = TryRun(ctx, postgres.DB(), GeneralIdleSweepLock, func() error { return nil })
		if err != nil {
			t.Fatalf("retry TryRun: %v", err)
		}
		if ran {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("lock not released after first TryRun completed")
}

func TestPostgresVolumesJSONB(t *testing.T) {
	pgStore := openTestPostgresStore(t)
	now := time.Now().Unix()

	emptyID := uuid.New().String()
	t.Cleanup(func() { _ = pgStore.Delete(emptyID) })
	if err := pgStore.Create(&SandboxRecord{ID: emptyID, Status: "running", CreatedAt: now, LastActiveAt: now, Kind: sandboxkind.General}); err != nil {
		t.Fatalf("create without volumes: %v", err)
	}
	if got, err := pgStore.GetGeneralSandbox(emptyID); err != nil || got.Volumes != "" {
		t.Fatalf("sandbox without volumes = %+v, %v; want empty Volumes", got, err)
	}

	withVolID := uuid.New().String()
	t.Cleanup(func() { _ = pgStore.Delete(withVolID) })
	if err := pgStore.Create(&SandboxRecord{
		ID: withVolID, Status: "running", CreatedAt: now, LastActiveAt: now, Kind: sandboxkind.General,
		Volumes: `[{"name":"tools","mount_path":"/mnt/tools","attached":true}]`,
	}); err != nil {
		t.Fatalf("create with volumes: %v", err)
	}
	got, err := pgStore.GetGeneralSandbox(withVolID)
	if err != nil || !strings.Contains(got.Volumes, `"tools"`) {
		t.Fatalf("sandbox with volumes = %+v, %v; want tools volume", got, err)
	}

	if err := pgStore.Create(&SandboxRecord{
		ID: uuid.New().String(), Status: "running", CreatedAt: now, LastActiveAt: now, Kind: sandboxkind.General,
		Volumes: "not json",
	}); err == nil {
		t.Fatal("Create() accepted invalid JSON in JSONB column")
	}
}

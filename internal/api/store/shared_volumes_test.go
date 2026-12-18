package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newSQLiteSharedVolumes(t *testing.T) *SQLiteStore {
	t.Helper()
	sharedVolumes, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = sharedVolumes.Close() })
	return sharedVolumes
}

// randomSHA256 keeps rows of tests that share a Postgres database apart.
func randomSHA256() string {
	sum := sha256.Sum256([]byte(uuid.New().String()))
	return hex.EncodeToString(sum[:])
}

func randomVolumeName() string {
	return "volume-" + uuid.New().String()[:8]
}

// publishingRow is a row to start a publish of.
func publishingRow(sha, name string) *SharedVolume {
	return &SharedVolume{ID: uuid.New().String(), SHA256: sha, Name: name, PublishedBy: "volume_publisher"}
}

const (
	testMaxLive = 1 << 30 // 1 GiB
	testLease   = time.Minute
	// lapsedLease starts a publish whose lease has already ended.
	lapsedLease = -time.Minute
)

func startPublish(t *testing.T, sharedVolumes SharedVolumes, row *SharedVolume, lease time.Duration) {
	t.Helper()
	if live, err := sharedVolumes.StartSharedVolumePublish(context.Background(), row, lease, testMaxLive); err != nil || live != nil {
		t.Fatalf("start = %+v, %v; want nil, nil", live, err)
	}
}

func publishReady(t *testing.T, sharedVolumes SharedVolumes, sha, name string) *SharedVolume {
	t.Helper()
	row := publishingRow(sha, name)
	startPublish(t, sharedVolumes, row, testLease)
	row.TarBytes, row.TarEntries, row.TarContentBytes, row.TarDecompressedBytes = 10240, 3, 12, 10240
	if finished, err := sharedVolumes.FinishSharedVolumePublish(context.Background(), row); err != nil || !finished {
		t.Fatalf("finish = %v, %v; want true", finished, err)
	}
	return row
}

func TestSharedVolumes(t *testing.T) {
	testSharedVolumes(t, newSQLiteSharedVolumes(t))
}

func TestSharedVolumesConcurrentStarts(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	testConcurrentSharedVolumeStarts(t, []SharedVolumes{sqlite, sqlite})
}

func TestSharedVolumesConcurrentStartsStopAtTheLimit(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	testConcurrentSharedVolumeStartsStopAtTheLimit(t, []SharedVolumes{sqlite, sqlite}, func() int {
		return countLiveSharedVolumes(t, sqlite.db)
	})
}

// countLiveSharedVolumes counts the rows the limit of live volumes counts.
func countLiveSharedVolumes(t *testing.T, db *sql.DB) int {
	t.Helper()
	var liveRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM shared_volumes WHERE ` + sharedVolumesLive).Scan(&liveRows); err != nil {
		t.Fatal(err)
	}
	return liveRows
}

func TestSharedVolumesConcurrentDeletes(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	testConcurrentSharedVolumeDeletes(t, []SharedVolumes{sqlite, sqlite})
}

func TestSharedVolumeDeleteDuringFinish(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	testDeleteDuringFinish(t, []SharedVolumes{sqlite, sqlite})
}

// A start stops waiting for SQLite's one connection when its context ends.
func TestSQLiteSharedVolumeStartGivesUpWithItsContext(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	held, err := sqlite.beginImmediate()
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackConn(held)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sqlite.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), ""), testLease, testMaxLive)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("StartSharedVolumePublish() = %v, want the context's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartSharedVolumePublish() kept waiting for the connection")
	}
}

func TestSharedVolumesLimit(t *testing.T) {
	sqlite := newSQLiteSharedVolumes(t)
	ctx := context.Background()
	if _, err := sqlite.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), ""), testLease, 2); err != nil {
		t.Fatalf("first start: %v", err)
	}
	ready := publishReady(t, sqlite, randomSHA256(), "")
	over := publishingRow(randomSHA256(), "")
	if _, err := sqlite.StartSharedVolumePublish(ctx, over, testLease, 2); !errors.Is(err, ErrSharedVolumeLimit) {
		t.Fatalf("third start = %v, want ErrSharedVolumeLimit", err)
	}
	if got, err := sqlite.GetLiveSharedVolume(ctx, over.SHA256); err != nil || got != nil {
		t.Fatalf("get of the refused start = %+v, %v; want nil: its insert is rolled back", got, err)
	}
	// A deleted row doesn't count.
	if row, err := sqlite.MarkSharedVolumeDeleted(ctx, ready.SHA256); err != nil || row == nil {
		t.Fatalf("delete = %v, %v", row, err)
	}
	if _, err := sqlite.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), ""), testLease, 2); err != nil {
		t.Fatalf("start after a delete: %v", err)
	}
}

// testSharedVolumes runs against both backends.
func testSharedVolumes(t *testing.T, sharedVolumes SharedVolumes) {
	ctx := context.Background()

	t.Run("start, renew, finish, get and list", func(t *testing.T) {
		sha, name := randomSHA256(), randomVolumeName()
		row := publishingRow(sha, name)
		startPublish(t, sharedVolumes, row, testLease)
		if row.State != SharedVolumePublishing || row.CreatedAt == 0 || row.LeaseUntil != row.CreatedAt+60 {
			t.Fatalf("started row = %+v; want publishing, with a lease a minute from its start", row)
		}
		got, err := sharedVolumes.GetLiveSharedVolume(ctx, sha)
		if err != nil || got == nil || *got != *row {
			t.Fatalf("get publishing = %+v, %v; want %+v", got, err, row)
		}
		if listed, err := sharedVolumes.ListReadySharedVolumes(ctx, name); err != nil || len(listed) != 0 {
			t.Fatalf("list before ready = %v, %v; want none", listed, err)
		}
		if renewed, err := sharedVolumes.RenewSharedVolumePublish(ctx, row.ID, 2*testLease); err != nil || !renewed {
			t.Fatalf("renew = %v, %v; want true", renewed, err)
		}
		row.TarBytes, row.TarEntries, row.TarContentBytes, row.TarDecompressedBytes = 10240, 3, 12, 10240
		row.ImageBytes, row.ImageSHA256 = 4096, randomSHA256()
		if finished, err := sharedVolumes.FinishSharedVolumePublish(ctx, row); err != nil || !finished {
			t.Fatalf("finish = %v, %v; want true", finished, err)
		}
		if row.State != SharedVolumeReady || row.ReadyAt < row.CreatedAt || row.UpdatedAt != row.ReadyAt || row.LeaseUntil != 0 {
			t.Fatalf("finished row = %+v; want ready, at a time the database set", row)
		}
		if got, err = sharedVolumes.GetLiveSharedVolume(ctx, sha); err != nil || got == nil || *got != *row {
			t.Fatalf("get ready = %+v, %v; want %+v", got, err, row)
		}
		if renewed, err := sharedVolumes.RenewSharedVolumePublish(ctx, row.ID, testLease); err != nil || renewed {
			t.Fatalf("renew of a ready row = %v, %v; want false", renewed, err)
		}
		if failed, err := sharedVolumes.FailSharedVolumePublish(ctx, row.ID); err != nil || failed {
			t.Fatalf("fail of a ready row = %v, %v; want false", failed, err)
		}
		listed, err := sharedVolumes.ListReadySharedVolumes(ctx, name)
		if err != nil || len(listed) != 1 || listed[0].ID != row.ID {
			t.Fatalf("list by name = %v, %v; want the row", listed, err)
		}
	})

	t.Run("a live digest or name is refused", func(t *testing.T) {
		sha, name := randomSHA256(), randomVolumeName()
		ready := publishReady(t, sharedVolumes, sha, name)
		live, err := sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(sha, ""), testLease, testMaxLive)
		if !errors.Is(err, ErrSharedVolumeDigestLive) || live == nil || live.ID != ready.ID {
			t.Fatalf("start of a ready digest = %v, %v; want ErrSharedVolumeDigestLive with the row", live, err)
		}
		// Both indexes refuse it; the digest's row answers.
		live, err = sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(sha, name), testLease, testMaxLive)
		if !errors.Is(err, ErrSharedVolumeDigestLive) || live == nil || live.ID != ready.ID {
			t.Fatalf("start of a ready digest under its name = %v, %v; want ErrSharedVolumeDigestLive with the row", live, err)
		}
		if _, err := sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), name), testLease, testMaxLive); !errors.Is(err, ErrSharedVolumeNameTaken) {
			t.Fatalf("start of a taken name = %v, want ErrSharedVolumeNameTaken", err)
		}

		publishing := publishingRow(randomSHA256(), randomVolumeName())
		startPublish(t, sharedVolumes, publishing, testLease)
		live, err = sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(publishing.SHA256, ""), testLease, testMaxLive)
		if !errors.Is(err, ErrSharedVolumeDigestLive) || live == nil || live.State != SharedVolumePublishing {
			t.Fatalf("start of a publishing digest = %v, %v; want ErrSharedVolumeDigestLive", live, err)
		}
		if _, err := sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), publishing.Name), testLease, testMaxLive); !errors.Is(err, ErrSharedVolumeNameTaken) {
			t.Fatalf("start of a publishing name = %v, want ErrSharedVolumeNameTaken", err)
		}
	})

	t.Run("a lapsed lease is taken over", func(t *testing.T) {
		name := randomVolumeName()
		lapsed := publishingRow(randomSHA256(), name)
		startPublish(t, sharedVolumes, lapsed, lapsedLease)
		if got, err := sharedVolumes.GetLiveSharedVolume(ctx, lapsed.SHA256); err != nil || got != nil {
			t.Fatalf("get of a lapsed publish = %+v, %v; want nil", got, err)
		}
		startPublish(t, sharedVolumes, publishingRow(lapsed.SHA256, name), testLease)
		if renewed, err := sharedVolumes.RenewSharedVolumePublish(ctx, lapsed.ID, testLease); err != nil || renewed {
			t.Fatalf("renew of the lapsed row = %v, %v; want false", renewed, err)
		}
		if finished, err := sharedVolumes.FinishSharedVolumePublish(ctx, lapsed); err != nil || finished {
			t.Fatalf("finish of the lapsed row = %v, %v; want false", finished, err)
		}
		if failed, err := sharedVolumes.FailSharedVolumePublish(ctx, lapsed.ID); err != nil || !failed {
			t.Fatalf("fail of the lapsed row = %v, %v; want true: it is failed", failed, err)
		}

		// Another digest under a lapsed publish's name.
		byName := publishingRow(randomSHA256(), randomVolumeName())
		startPublish(t, sharedVolumes, byName, lapsedLease)
		startPublish(t, sharedVolumes, publishingRow(randomSHA256(), byName.Name), testLease)
		if renewed, err := sharedVolumes.RenewSharedVolumePublish(ctx, byName.ID, testLease); err != nil || renewed {
			t.Fatalf("renew of the row whose name was taken over = %v, %v; want false", renewed, err)
		}
	})

	t.Run("naming a ready volume", func(t *testing.T) {
		unnamed := publishReady(t, sharedVolumes, randomSHA256(), "")
		other := publishReady(t, sharedVolumes, randomSHA256(), randomVolumeName())
		if _, err := sharedVolumes.NameReadySharedVolume(ctx, unnamed.ID, other.Name); !errors.Is(err, ErrSharedVolumeNameTaken) {
			t.Fatalf("name with a taken name = %v, want ErrSharedVolumeNameTaken", err)
		}
		if _, err := sharedVolumes.NameReadySharedVolume(ctx, unnamed.ID, ""); !errors.Is(err, ErrSharedVolumeNameEmpty) {
			t.Fatalf("name with an empty name = %v, want ErrSharedVolumeNameEmpty", err)
		}
		name := randomVolumeName()
		if stored, err := sharedVolumes.NameReadySharedVolume(ctx, unnamed.ID, name); err != nil || stored != name {
			t.Fatalf("name = %q, %v; want %q", stored, err, name)
		}
		if stored, err := sharedVolumes.NameReadySharedVolume(ctx, unnamed.ID, randomVolumeName()); err != nil || stored != name {
			t.Fatalf("second name = %q, %v; want %q: one name per volume", stored, err, name)
		}
		if stored, err := sharedVolumes.NameReadySharedVolume(ctx, uuid.New().String(), randomVolumeName()); err != nil || stored != "" {
			t.Fatalf("name of a missing row = %q, %v; want none", stored, err)
		}
		publishing := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, publishing, testLease)
		if stored, err := sharedVolumes.NameReadySharedVolume(ctx, publishing.ID, randomVolumeName()); err != nil || stored != "" {
			t.Fatalf("name of a publishing row = %q, %v; want none", stored, err)
		}
		if got, _ := sharedVolumes.GetLiveSharedVolume(ctx, unnamed.SHA256); got == nil || got.Name != name {
			t.Fatalf("get after naming = %+v", got)
		}
	})

	t.Run("delete hides a ready volume and frees its name", func(t *testing.T) {
		name := randomVolumeName()
		ready := publishReady(t, sharedVolumes, randomSHA256(), name)
		deleted, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, ready.SHA256)
		if err != nil || deleted == nil || deleted.State != SharedVolumeDeleted || deleted.ID != ready.ID {
			t.Fatalf("delete = %+v, %v; want the row, deleted", deleted, err)
		}
		if got, err := sharedVolumes.GetLiveSharedVolume(ctx, ready.SHA256); err != nil || got != nil {
			t.Fatalf("get after delete = %+v, %v; want nil", got, err)
		}
		if again, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, ready.SHA256); err != nil || again != nil {
			t.Fatalf("second delete = %+v, %v; want nil", again, err)
		}
		startPublish(t, sharedVolumes, publishingRow(randomSHA256(), name), testLease)
		startPublish(t, sharedVolumes, publishingRow(ready.SHA256, ""), testLease)
	})

	t.Run("delete leaves a publishing volume, and fails a lapsed one", func(t *testing.T) {
		publishing := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, publishing, testLease)
		got, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, publishing.SHA256)
		if err != nil || got == nil || got.State != SharedVolumePublishing {
			t.Fatalf("delete while publishing = %+v, %v; want the publishing row", got, err)
		}
		lapsed := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, lapsed, lapsedLease)
		if got, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, lapsed.SHA256); err != nil || got != nil {
			t.Fatalf("delete after the lease ended = %+v, %v; want nil", got, err)
		}
		if failed, err := sharedVolumes.FailSharedVolumePublish(ctx, lapsed.ID); err != nil || !failed {
			t.Fatalf("the lapsed row is failed = %v, %v; want true", failed, err)
		}
	})

	t.Run("purge takes failed and deleted rows only", func(t *testing.T) {
		ready := publishReady(t, sharedVolumes, randomSHA256(), "")
		if purged, err := sharedVolumes.PurgeSharedVolume(ctx, ready.ID); err != nil || purged {
			t.Fatalf("purge of a ready row = %v, %v; want false", purged, err)
		}
		if _, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, ready.SHA256); err != nil {
			t.Fatal(err)
		}
		if purged, err := sharedVolumes.PurgeSharedVolume(ctx, ready.ID); err != nil || !purged {
			t.Fatalf("purge of a deleted row = %v, %v; want true", purged, err)
		}
		if purged, err := sharedVolumes.PurgeSharedVolume(ctx, ready.ID); err != nil || purged {
			t.Fatalf("second purge = %v, %v; want false", purged, err)
		}
		publishing := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, publishing, testLease)
		if purged, err := sharedVolumes.PurgeSharedVolume(ctx, publishing.ID); err != nil || purged {
			t.Fatalf("purge of a publishing row = %v, %v; want false", purged, err)
		}
		if failed, err := sharedVolumes.FailSharedVolumePublish(ctx, publishing.ID); err != nil || !failed {
			t.Fatalf("fail = %v, %v; want true", failed, err)
		}
		if purged, err := sharedVolumes.PurgeSharedVolume(ctx, publishing.ID); err != nil || !purged {
			t.Fatalf("purge of a failed row = %v, %v; want true", purged, err)
		}
	})

	t.Run("the sweep fails lapsed leases and lists what may be purged", func(t *testing.T) {
		lapsed := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, lapsed, lapsedLease)
		live := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, live, testLease)
		ready := publishReady(t, sharedVolumes, randomSHA256(), "")
		deleted := publishReady(t, sharedVolumes, randomSHA256(), "")
		if _, err := sharedVolumes.MarkSharedVolumeDeleted(ctx, deleted.SHA256); err != nil {
			t.Fatal(err)
		}
		failed := publishingRow(randomSHA256(), "")
		startPublish(t, sharedVolumes, failed, testLease)
		if ok, err := sharedVolumes.FailSharedVolumePublish(ctx, failed.ID); err != nil || !ok {
			t.Fatalf("fail = %v, %v", ok, err)
		}

		count, err := sharedVolumes.FailLapsedSharedVolumePublishes(ctx)
		if err != nil || count < 1 {
			t.Fatalf("FailLapsedSharedVolumePublishes() = %d, %v; want the lapsed row at least", count, err)
		}
		if got, err := sharedVolumes.GetLiveSharedVolume(ctx, live.SHA256); err != nil || got == nil || got.State != SharedVolumePublishing {
			t.Fatalf("the row with a live lease = %+v, %v; want it publishing", got, err)
		}

		purgeable := func(minAge time.Duration) map[string]bool {
			t.Helper()
			rows, err := sharedVolumes.ListPurgeableSharedVolumes(ctx, minAge, SharedVolumePosition{}, 1_000_000)
			if err != nil {
				t.Fatal(err)
			}
			listed := map[string]bool{}
			for index, row := range rows {
				listed[row.ID] = true
				if index > 0 && row.UpdatedAt < rows[index-1].UpdatedAt {
					t.Fatalf("row %d changed later than the one after it", index-1)
				}
			}
			return listed
		}
		if early := purgeable(time.Hour); len(early) != 0 {
			t.Fatalf("purgeable an hour after failing or deleting = %v; want none", early)
		}
		if now := purgeable(0); !now[deleted.ID] || !now[failed.ID] || !now[lapsed.ID] || now[live.ID] || now[ready.ID] {
			t.Fatalf("purgeable at once = %v; want the deleted and the failed rows", now)
		}
		// Pages of one row, each after the last, list every row once.
		all, err := sharedVolumes.ListPurgeableSharedVolumes(ctx, 0, SharedVolumePosition{}, 1_000_000)
		if err != nil {
			t.Fatal(err)
		}
		var paged []string
		var after SharedVolumePosition
		for {
			page, err := sharedVolumes.ListPurgeableSharedVolumes(ctx, 0, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			if len(page) != 1 {
				t.Fatalf("a page with a limit of 1 has %d rows", len(page))
			}
			paged = append(paged, page[0].ID)
			after = SharedVolumePosition{UpdatedAt: page[0].UpdatedAt, ID: page[0].ID}
		}
		if len(paged) != len(all) {
			t.Fatalf("paging listed %d rows, want %d as in one full list", len(paged), len(all))
		}
		for index, row := range all {
			if paged[index] != row.ID {
				t.Fatalf("paging listed %s at %d, want %s as in one full list", paged[index], index, row.ID)
			}
		}
	})

	t.Run("list is newest first", func(t *testing.T) {
		older := publishReady(t, sharedVolumes, randomSHA256(), "")
		// ready_at counts whole seconds of the database clock.
		time.Sleep(1100 * time.Millisecond)
		newer := publishReady(t, sharedVolumes, randomSHA256(), "")
		listed, err := sharedVolumes.ListReadySharedVolumes(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		position := map[string]int{}
		for index, row := range listed {
			position[row.ID] = index
			if index > 0 && row.ReadyAt > listed[index-1].ReadyAt {
				t.Fatalf("row %d is newer than the one before it", index)
			}
		}
		olderAt, olderFound := position[older.ID]
		newerAt, newerFound := position[newer.ID]
		if !olderFound || !newerFound || newerAt > olderAt {
			t.Fatalf("list has the newer row at %d and the older at %d; want both, newer first", newerAt, olderAt)
		}
	})
}

// testConcurrentSharedVolumeStarts starts publishing one digest from every
// store at once: exactly one wins, the others see its row.
func testConcurrentSharedVolumeStarts(t *testing.T, stores []SharedVolumes) {
	ctx := context.Background()
	sha := randomSHA256()
	const perStore = 4
	var (
		wait   sync.WaitGroup
		mutex  sync.Mutex
		won    int
		others int
	)
	// Holds every start back until all of them are running.
	start := make(chan struct{})
	for _, sharedVolumes := range stores {
		for range perStore {
			wait.Go(func() {
				<-start
				_, err := sharedVolumes.StartSharedVolumePublish(ctx, publishingRow(sha, ""), testLease, testMaxLive)
				mutex.Lock()
				defer mutex.Unlock()
				switch {
				case err == nil:
					won++
				case errors.Is(err, ErrSharedVolumeDigestLive):
					others++
				default:
					t.Errorf("start: %v", err)
				}
			})
		}
	}
	close(start)
	wait.Wait()
	if won != 1 || others != len(stores)*perStore-1 {
		t.Fatalf("won %d, refused %d; want 1 and the rest", won, others)
	}
}

// testConcurrentSharedVolumeStartsStopAtTheLimit starts publishing different
// digests from every store at once, with room for fewer than start: exactly as
// many as there is room for win, the others see the limit. countLiveRows
// counts the rows the limit counts.
func testConcurrentSharedVolumeStartsStopAtTheLimit(t *testing.T, stores []SharedVolumes, countLiveRows func() int) {
	ctx := context.Background()
	const rounds, room, perStore = 3, 5, 8
	for range rounds {
		maxLive := countLiveRows() + room
		var (
			wait    sync.WaitGroup
			mutex   sync.Mutex
			started int
			refused int
		)
		start := make(chan struct{})
		for _, records := range stores {
			for range perStore {
				wait.Go(func() {
					<-start
					_, err := records.StartSharedVolumePublish(ctx, publishingRow(randomSHA256(), ""), testLease, maxLive)
					mutex.Lock()
					defer mutex.Unlock()
					switch {
					case err == nil:
						started++
					case errors.Is(err, ErrSharedVolumeLimit):
						refused++
					default:
						t.Errorf("start: %v", err)
					}
				})
			}
		}
		close(start)
		wait.Wait()
		if started != room || refused != len(stores)*perStore-room || countLiveRows() != maxLive {
			t.Fatalf("started %d and refused %d, with %d live rows of at most %d; want %d started", started, refused, countLiveRows(), maxLive, room)
		}
	}
}

// testConcurrentSharedVolumeDeletes deletes one ready volume from every store
// at once: exactly one delete gets the row, the others find none.
func testConcurrentSharedVolumeDeletes(t *testing.T, stores []SharedVolumes) {
	ctx := context.Background()
	sha := randomSHA256()
	publishReady(t, stores[0], sha, "")
	const perStore = 4
	var (
		wait    sync.WaitGroup
		mutex   sync.Mutex
		deleted int
	)
	start := make(chan struct{})
	for _, records := range stores {
		for range perStore {
			wait.Go(func() {
				<-start
				row, err := records.MarkSharedVolumeDeleted(ctx, sha)
				mutex.Lock()
				defer mutex.Unlock()
				switch {
				case err != nil:
					t.Errorf("delete: %v", err)
				case row == nil:
				case row.State == SharedVolumeDeleted:
					deleted++
				default:
					t.Errorf("delete returned a %s row", row.State)
				}
			})
		}
	}
	close(start)
	wait.Wait()
	if deleted != 1 {
		t.Fatalf("%d deletes got the row, want 1", deleted)
	}
}

// testDeleteDuringFinish deletes volumes whose publish finishes at the same
// time: each delete gets the volume, deleted or still publishing, never
// nothing.
func testDeleteDuringFinish(t *testing.T, stores []SharedVolumes) {
	ctx := context.Background()
	for range 200 {
		row := publishingRow(randomSHA256(), "")
		startPublish(t, stores[0], row, testLease)
		sha := row.SHA256
		var (
			wait      sync.WaitGroup
			found     *SharedVolume
			deleteErr error
		)
		start := make(chan struct{})
		wait.Go(func() {
			<-start
			if _, err := stores[0].FinishSharedVolumePublish(ctx, row); err != nil {
				t.Errorf("finish: %v", err)
			}
		})
		wait.Go(func() {
			<-start
			found, deleteErr = stores[1].MarkSharedVolumeDeleted(ctx, sha)
		})
		close(start)
		wait.Wait()
		if deleteErr != nil {
			t.Fatalf("delete: %v", deleteErr)
		}
		if found == nil {
			live, _ := stores[0].GetLiveSharedVolume(ctx, sha)
			t.Fatalf("delete during the finish found no volume; the volume is %+v", live)
		}
	}
}

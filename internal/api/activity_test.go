package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// fakeActivityStore records the batches RecordActivity gets, and fails them while
// fail is set.
type fakeActivityStore struct {
	mu      sync.Mutex
	batches []map[string]int64
	timeout time.Duration // left on the context of the last call
	fail    error
}

func (s *fakeActivityStore) RecordActivity(ctx context.Context, batch map[string]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches = append(s.batches, maps.Clone(batch))
	if deadline, ok := ctx.Deadline(); ok {
		s.timeout = time.Until(deadline)
	}
	return s.fail
}

func (s *fakeActivityStore) setFail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

func (s *fakeActivityStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.batches)
}

// drain returns the batches since the last drain.
func (s *fakeActivityStore) drain() []map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	batches := s.batches
	s.batches = nil
	return batches
}

// t0 is the test recorder's starting clock.
const t0 = int64(1_000_000)

func newTestActivityRecorder(t *testing.T, cfg *config.APIConfig) (*ActivityRecorder, *fakeActivityStore, func(int64)) {
	t.Helper()
	fakeStore := &fakeActivityStore{}
	activity := NewActivityRecorder(fakeStore, cfg)
	var mu sync.Mutex
	clock := t0
	activity.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return time.Unix(clock, 0)
	}
	setClock := func(sec int64) {
		mu.Lock()
		defer mu.Unlock()
		clock = sec
	}
	return activity, fakeStore, setClock
}

func wantBatches(t *testing.T, fakeStore *fakeActivityStore, want ...map[string]int64) {
	t.Helper()
	got := fakeStore.drain()
	if len(got) != len(want) {
		t.Fatalf("batches = %v, want %v", got, want)
	}
	for index := range want {
		if !maps.Equal(got[index], want[index]) {
			t.Fatalf("batches = %v, want %v", got, want)
		}
	}
}

func row(id, status string, lastActiveAt int64) *store.SandboxRecord {
	return &store.SandboxRecord{Kind: sandboxkind.General, ID: id, Status: status, LastActiveAt: lastActiveAt}
}

func (a *ActivityRecorder) tracked(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.bySandboxID[id]
	return ok
}

// A burst of requests costs one row in one statement, with the latest request.
func TestActivityRecorderWritesEachSandboxOnceWithItsLatestRequest(t *testing.T) {
	activity, fakeStore, setClock := newTestActivityRecorder(t, nil)
	activity.write()
	wantBatches(t, fakeStore) // nothing to write, no statement

	for range 100 {
		activity.trackResponse(row("a", "running", t0))()
	}
	setClock(t0 + 2)
	activity.trackResponse(row("a", "running", t0))()
	activity.trackResponse(row("b", "running", t0))()
	activity.write()
	wantBatches(t, fakeStore, map[string]int64{"a": t0 + 2, "b": t0 + 2})

	// A second already written is not written again.
	activity.trackResponse(row("a", "running", t0))()
	activity.write()
	wantBatches(t, fakeStore)
	if activity.tracked("a") || activity.tracked("b") {
		t.Fatal("sandboxes still tracked after a write with nothing new")
	}
}

// Sandboxes of every kind are written in the same batch.
func TestActivityRecorderWritesEveryKind(t *testing.T) {
	sqlite, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	recs := []*store.SandboxRecord{
		{ID: "d", Kind: sandboxkind.General, Status: "running", LastActiveAt: t0},
		{ID: "c", Kind: sandboxkind.Code, Name: "n", Status: "running", LastActiveAt: t0},
	}
	for _, rec := range recs {
		rec.TenantID = store.AdminTenantID
		if err := sqlite.Create(rec); err != nil {
			t.Fatalf("create %s: %v", rec.ID, err)
		}
	}
	activity := NewActivityRecorder(sqlite, nil)
	activity.now = func() time.Time { return time.Unix(t0+5, 0) }
	for _, rec := range recs {
		activity.trackResponse(rec)()
	}
	if !activity.write() {
		t.Fatal("write failed")
	}
	for _, rec := range recs {
		got, err := sqlite.GetAnyKind(rec.ID)
		if err != nil || got == nil || got.LastActiveAt != t0+5 {
			t.Fatalf("%s sandbox after write: %+v err=%v, want last_active_at %d", rec.Kind, got, err, t0+5)
		}
	}
}

func TestActivityRecorderRetriesAFailedWriteWithTheLatestRequest(t *testing.T) {
	activity, fakeStore, setClock := newTestActivityRecorder(t, nil)
	fakeStore.setFail(errors.New("database unavailable"))
	activity.trackResponse(row("a", "running", t0))()
	activity.trackResponse(row("b", "running", t0))()
	activity.write()
	wantBatches(t, fakeStore, map[string]int64{"a": t0, "b": t0})

	fakeStore.setFail(nil)
	setClock(t0 + 3)
	activity.trackResponse(row("a", "running", t0))()
	activity.write()
	wantBatches(t, fakeStore, map[string]int64{"a": t0 + 3, "b": t0})
	activity.write()
	wantBatches(t, fakeStore)
}

// A response still streaming is written at every write, so a long command
// keeps its sandbox from going idle. When it ends, the end is written once.
func TestActivityRecorderWritesOpenResponsesUntilTheyEnd(t *testing.T) {
	activity, fakeStore, setClock := newTestActivityRecorder(t, nil)
	end := activity.trackResponse(row("sb", "running", t0))
	for _, at := range []int64{t0, t0 + 5, t0 + 10} {
		setClock(at)
		activity.write()
		wantBatches(t, fakeStore, map[string]int64{"sb": at})
	}

	setClock(t0 + 12)
	end()
	end() // the proxy may close a body twice
	setClock(t0 + 15)
	activity.write()
	wantBatches(t, fakeStore, map[string]int64{"sb": t0 + 12})
	activity.write()
	wantBatches(t, fakeStore)
	if activity.tracked("sb") {
		t.Fatal("sandbox still tracked after its response ended and was written")
	}
}

// Past MaxResponseActivity a response stops counting, so a client that stops
// reading cannot keep its sandbox from idling. Its end then counts for nothing.
func TestActivityRecorderStopsCountingAResponseAfterMaxResponseActivity(t *testing.T) {
	activity, fakeStore, setClock := newTestActivityRecorder(t, &config.APIConfig{MaxResponseActivity: 20 * time.Millisecond})
	end := activity.trackResponse(row("sb", "running", t0))
	activity.write()
	wantBatches(t, fakeStore, map[string]int64{"sb": t0})
	waitFor(t, "the response to stop counting", func() bool { return activity.numActiveRequests("sb") == 0 })

	setClock(t0 + 5)
	activity.write()
	wantBatches(t, fakeStore)
	end()
	activity.write()
	wantBatches(t, fakeStore)
}

func TestActivityRecorderLateHeadersDoNotRestartExpiredRequest(t *testing.T) {
	activity, fakeStore, setClock := newTestActivityRecorder(t, &config.APIConfig{MaxResponseActivity: 20 * time.Millisecond})
	confirm, end := activity.trackRequest(row("sb", "running", t0))
	waitFor(t, "the upload to stop counting", func() bool { return activity.numActiveRequests("sb") == 0 })
	setClock(t0 + 5)
	confirm()
	activity.write()
	end()
	activity.write()
	wantBatches(t, fakeStore)
}

// A wake, or a request after a quiet spell, asks Run to write at once.
func TestActivityRecorderAsksForAWriteOnWakeAndAfterQuiet(t *testing.T) {
	activity, _, _ := newTestActivityRecorder(t, nil) // 5s interval: a 10s lag
	asked := func() bool {
		select {
		case <-activity.writeNow:
			return true
		default:
			return false
		}
	}
	for _, tc := range []struct {
		name string
		rec  *store.SandboxRecord
		want bool
	}{
		{"running, written within the lag", row("fresh", "running", t0-10), false},
		{"running, written before the lag", row("quiet", "running", t0-11), true},
		{"stopped", row("woken", "stopped", t0), true},
	} {
		activity.trackResponse(tc.rec)()
		if got := asked(); got != tc.want {
			t.Fatalf("%s: asked for a write = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Run writes every interval, when asked, and once more when it stops; each
// write may take up to one interval.
func TestActivityRecorderRunWritesOnTickOnRequestAndOnStop(t *testing.T) {
	run := func(t *testing.T, interval time.Duration) (*ActivityRecorder, *fakeActivityStore, func()) {
		t.Helper()
		activity, fakeStore, _ := newTestActivityRecorder(t, &config.APIConfig{ActivityWriteInterval: interval})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			activity.Run(ctx)
			close(done)
		}()
		stop := func() {
			cancel()
			<-done
		}
		t.Cleanup(stop)
		return activity, fakeStore, stop
	}

	t.Run("tick", func(t *testing.T) {
		activity, fakeStore, _ := run(t, 10*time.Millisecond)
		activity.trackResponse(row("sb", "running", t0))()
		waitFor(t, "a tick to write", func() bool { return fakeStore.count() == 1 })
		wantBatches(t, fakeStore, map[string]int64{"sb": t0})
	})

	t.Run("asked and stop", func(t *testing.T) {
		activity, fakeStore, stop := run(t, time.Hour)
		activity.trackResponse(row("woken", "stopped", t0))()
		waitFor(t, "the wake to be written", func() bool { return fakeStore.count() == 1 })
		activity.trackResponse(row("later", "running", t0))()
		stop()
		wantBatches(t, fakeStore, map[string]int64{"woken": t0}, map[string]int64{"later": t0})
		if fakeStore.timeout <= 59*time.Minute || fakeStore.timeout > time.Hour {
			t.Fatalf("write timeout = %s, want one interval (1h)", fakeStore.timeout)
		}
	})
}

// After a failed write, Run waits for the next tick instead of writing again
// for every wake, so a database that refuses writes is not asked once per
// request. Once a write succeeds, wakes write at once again.
func TestActivityRecorderRunRetriesAFailedWriteAtTheNextTickOnly(t *testing.T) {
	const interval = time.Second
	activity, fakeStore, _ := newTestActivityRecorder(t, &config.APIConfig{ActivityWriteInterval: interval})
	fakeStore.setFail(errors.New("database is read-only"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		activity.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	activity.trackResponse(row("first", "stopped", t0))()
	waitFor(t, "the failed write", func() bool { return fakeStore.count() == 1 })
	for index := range 20 {
		activity.trackResponse(row(fmt.Sprintf("woken-%d", index), "stopped", t0))()
	}
	time.Sleep(50 * time.Millisecond)
	if writeCount := fakeStore.count(); writeCount != 1 {
		t.Fatalf("writes after a failed one = %d, want 1 until the next tick", writeCount)
	}

	fakeStore.setFail(nil)
	waitFor(t, "the tick to retry", func() bool { return fakeStore.count() == 2 })
	if retry := fakeStore.drain()[1]; len(retry) != 21 {
		t.Fatalf("retry wrote %d sandboxes, want all 21", len(retry))
	}

	activity.trackResponse(row("after", "stopped", t0))()
	deadline := time.Now().Add(interval / 2)
	for fakeStore.count() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a wake after a successful write waited for the tick")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Requests may arrive while a write runs; none of them is lost.
func TestActivityRecorderKeepsRequestsThatArriveDuringWrites(t *testing.T) {
	activity, fakeStore, _ := newTestActivityRecorder(t, nil)
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
				activity.write()
			}
		}
	}()
	var requests sync.WaitGroup
	for index := range 8 {
		requests.Go(func() {
			for range 200 {
				activity.trackResponse(row(fmt.Sprintf("sb-%d", index%3), "running", t0))()
			}
		})
	}
	requests.Wait()
	close(stop)
	<-writerDone
	activity.write()

	written := make(map[string]int64)
	for _, batch := range fakeStore.drain() {
		maps.Copy(written, batch)
	}
	if want := map[string]int64{"sb-0": t0, "sb-1": t0, "sb-2": t0}; !maps.Equal(written, want) {
		t.Fatalf("written = %v, want %v", written, want)
	}
}

func TestActivityLagIsTwiceTheWriteInterval(t *testing.T) {
	if got := activityLag(nil); got != 10*time.Second {
		t.Fatalf("default lag = %s, want 10s", got)
	}
	if got := activityLag(&config.APIConfig{ActivityWriteInterval: time.Second}); got != 2*time.Second {
		t.Fatalf("lag = %s, want 2s", got)
	}
}

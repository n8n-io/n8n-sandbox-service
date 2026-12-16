// Record when this API pod last served each sandbox and write the
// last_active_at times in batches. The idle sweeper uses these times to find
// idle sandboxes.

package api

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/store"
)

func activityWriteInterval(cfg *config.APIConfig) time.Duration {
	if cfg == nil || cfg.ActivityWriteInterval <= 0 {
		return config.DefaultActivityWriteInterval
	}
	return cfg.ActivityWriteInterval
}

// activityLag is how long last_active_at can trail a sandbox's last use: up to
// one interval until the next write starts, and up to one interval for that
// write ("Sandbox activity" in docs/architecture.md).
func activityLag(cfg *config.APIConfig) time.Duration {
	return 2 * activityWriteInterval(cfg)
}

func maxResponseActivity(cfg *config.APIConfig) time.Duration {
	if cfg == nil || cfg.MaxResponseActivity <= 0 {
		return config.DefaultMaxResponseActivity
	}
	return cfg.MaxResponseActivity
}

// activityStore is the store of the activity recorder. It writes the activity
// of sandboxes of every kind.
type activityStore interface {
	RecordActivity(ctx context.Context, lastActiveAt map[string]int64) error
}

// ActivityRecorder collects which sandboxes this API pod serves and writes
// their last_active_at in one statement per interval, from Run.
type ActivityRecorder struct {
	store               activityStore
	interval            time.Duration
	maxResponseActivity time.Duration
	now                 func() time.Time
	writeNow            chan struct{} // asks Run to write before the next tick

	mu          sync.Mutex
	bySandboxID map[string]*sandboxActivity
}

type sandboxActivity struct {
	// numActiveRequests includes code tasks still uploading or waiting for headers.
	numActiveRequests int
	// lastActiveAt is when this pod last saw the sandbox in use, in unix
	// seconds: a response started or ended, or a request was open at a write.
	lastActiveAt int64
	// unwritten is set while lastActiveAt has not been written yet.
	unwritten bool
}

// activeAt records use at unixSecond, a unix second. A second already collected for a
// write is not collected again.
func (e *sandboxActivity) activeAt(unixSecond int64) {
	if unixSecond > e.lastActiveAt {
		e.lastActiveAt = unixSecond
		e.unwritten = true
	}
}

func NewActivityRecorder(activityRecords activityStore, cfg *config.APIConfig) *ActivityRecorder {
	return &ActivityRecorder{
		store:               activityRecords,
		interval:            activityWriteInterval(cfg),
		maxResponseActivity: maxResponseActivity(cfg),
		now:                 time.Now,
		writeNow:            make(chan struct{}, 1),
		bySandboxID:         make(map[string]*sandboxActivity),
	}
}

// Run writes the collected activity every interval until ctx is done, then
// once more, so a pod that shuts down keeps its last requests.
func (a *ActivityRecorder) Run(ctx context.Context) {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	writeNow := a.writeNow
	for {
		select {
		case <-ctx.Done():
			a.write()
			return
		case <-ticker.C:
		case <-writeNow:
		}
		if a.write() {
			writeNow = a.writeNow
		} else {
			// Retried at the next tick, not once per request.
			writeNow = nil
		}
	}
}

// write stores everything collected since the last write in one statement. A
// failed write is retried by the next one.
func (a *ActivityRecorder) write() (ok bool) {
	batch := a.takeUnwritten()
	if len(batch) == 0 {
		return true
	}
	// One interval at most, so the next write starts on time.
	ctx, cancel := context.WithTimeout(context.Background(), a.interval)
	err := a.store.RecordActivity(ctx, batch)
	cancel()
	if err == nil {
		return true
	}
	slog.Error("record sandbox activity failed", "sandboxes", len(batch), "err", err)
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, at := range batch {
		activityEntry := a.entryLocked(id)
		activityEntry.lastActiveAt = max(activityEntry.lastActiveAt, at)
		activityEntry.unwritten = true
	}
	return false
}

// takeUnwritten returns the last_active_at to write for each sandbox, marks
// them written, and forgets sandboxes with nothing new to write.
func (a *ActivityRecorder) takeUnwritten() map[string]int64 {
	now := a.now().Unix()
	a.mu.Lock()
	defer a.mu.Unlock()
	batch := make(map[string]int64)
	for id, activityEntry := range a.bySandboxID {
		if activityEntry.numActiveRequests > 0 {
			activityEntry.activeAt(now)
		}
		switch {
		case activityEntry.unwritten:
			batch[id] = activityEntry.lastActiveAt
			activityEntry.unwritten = false
		case activityEntry.numActiveRequests == 0:
			delete(a.bySandboxID, id)
		}
	}
	return batch
}

// trackResponse counts a response from the sandbox as activity from now until
// the returned end is called, for at most maxResponseActivity.
func (a *ActivityRecorder) trackResponse(rec *store.SandboxRecord) (end func()) {
	confirm, end := a.trackRequest(rec)
	confirm()
	return end
}

// trackRequest includes the request in periodic writes before headers arrive.
// Call confirm once when the runner sends headers for a response that counts
// as activity. It records the start of the response.
// Defer end immediately so tracking stops even if the request fails. Call end
// early if the response does not count. It is safe to call end more than once.
// Only confirmed responses record completion, so a quick failure between
// writes does not refresh the sandbox.
func (a *ActivityRecorder) trackRequest(rec *store.SandboxRecord) (confirm, end func()) {
	a.mu.Lock()
	activityEntry := a.entryLocked(rec.ID)
	activityEntry.numActiveRequests++
	a.mu.Unlock()

	var finished, confirmed bool // protected by a.mu
	finish := func() {
		finished = true
		activityEntry.numActiveRequests--
	}
	// One limit covers both a stalled upload and a stalled reader.
	timer := time.AfterFunc(a.maxResponseActivity, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		finish()
	})
	end = func() {
		if !timer.Stop() {
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		finish()
		if confirmed {
			activityEntry.activeAt(a.now().Unix())
		}
	}
	confirm = func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if finished {
			return
		}
		confirmed = true
		now := a.now().Unix()
		activityEntry.activeAt(now)
		a.requestEarlyWrite(rec, now)
	}
	return confirm, end
}

func (a *ActivityRecorder) requestEarlyWrite(rec *store.SandboxRecord, now int64) {
	// A wake, or the first request after a quiet spell (the row is older than
	// the lag, so no pod has written it lately), asks for a write now rather
	// than at the next tick, so GET shows the sandbox running, and the sweeper
	// sees the request, about one database round trip later.
	if rec.Status != "running" || now-rec.LastActiveAt > idleSeconds(2*a.interval) {
		select {
		case a.writeNow <- struct{}{}:
		default: // a write is already due
		}
	}
}

func (a *ActivityRecorder) entryLocked(id string) *sandboxActivity {
	activityEntry, ok := a.bySandboxID[id]
	if !ok {
		activityEntry = &sandboxActivity{}
		a.bySandboxID[id] = activityEntry
	}
	return activityEntry
}

// The reverse proxy always closes the body, so end always runs.
type activityBody struct {
	io.ReadCloser
	end func()
}

func (b activityBody) Close() error {
	err := b.ReadCloser.Close()
	b.end()
	return err
}

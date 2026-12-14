// This file drains the code sandboxes that become draining and deletes each
// one when its daemon has drained.

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/n8n-io/sandbox-service/internal/api/config"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

// codeDrainRetryPause is the time between a drain that failed and the next
// drain of the same sandbox. A var so tests can shrink it.
var codeDrainRetryPause = 30 * time.Second

var errRunnerTLSNotSet = errors.New("api: the code drainer needs the runner TLS files")

// CodeDrainer drains code sandboxes in the background and deletes each one
// when its daemon has drained. It runs one job for each sandbox that Drain
// gets, and a job ends at the drain timeout of its sandbox at the latest. So
// the jobs are at most the code sandboxes that became draining in the last
// codeDrainTimeout. A job holds one request to the runner, and one sandbox
// lock connection only while it deletes. The drain timeout sweep deletes the
// sandboxes that the jobs leave.
type CodeDrainer struct {
	// ctx ends all jobs. A job that sees its end starts no drain and no delete.
	ctx      context.Context
	store    codeSandboxStore
	registry registry.RunnerRegistry
	config   *config.APIConfig
	metrics  *metrics.APIRecorder
	// runner sends the drains on connections of its own.
	runner *http.Client
	// deleteSlots bounds the deletes that run at the same time.
	deleteSlots *semaphore.Weighted
}

// NewCodeDrainer returns a drainer whose jobs end when ctx ends. It fails
// without the runner TLS files of cfg, so that no drain goes out without the
// client certificate.
func NewCodeDrainer(ctx context.Context, sandboxStore codeSandboxStore, reg registry.RunnerRegistry, cfg *config.APIConfig, mrec *metrics.APIRecorder) (*CodeDrainer, error) {
	transport, err := newRunnerTransport(cfg)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		return nil, errRunnerTLSNotSet
	}
	return &CodeDrainer{
		ctx:         ctx,
		store:       sandboxStore,
		registry:    reg,
		config:      cfg,
		metrics:     mrec,
		runner:      &http.Client{Transport: transport, CheckRedirect: returnRedirect},
		deleteSlots: semaphore.NewWeighted(config.CodeDrainDeleteConcurrency),
	}, nil
}

// CountDrainingCodeSandboxes returns a function that returns the number of
// code sandboxes that are draining in sandboxStore. After a store error, the
// function logs a warning and returns 0.
func CountDrainingCodeSandboxes(sandboxStore store.SandboxStore) func() float64 {
	return func() float64 {
		count, err := sandboxStore.Count(store.SandboxFilter{Kinds: []store.Kind{store.KindCode}, Draining: true})
		if err != nil {
			slog.Warn("metrics: count draining code sandboxes", "error", err)
			return 0
		}
		return float64(count)
	}
}

// returnRedirect makes a client return a redirect as the answer. No runner
// route redirects, and a client that follows one sends the runner API key to
// the new address.
func returnRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// Drain starts the job of each record and returns at once. The caller gives
// each sandbox one time, when it makes the sandbox draining.
func (d *CodeDrainer) Drain(records []*store.SandboxRecord) {
	for _, rec := range records {
		go d.drainThenDelete(rec)
	}
}

// drainThenDelete is the job of one sandbox. It sends a drain to the runner
// and deletes the sandbox when the runner answers that the daemon has drained
// or that the sandbox is gone. After any other answer or error, it sends the
// drain again after codeDrainRetryPause. It ends at the drain timeout of rec
// at the latest, and deletes nothing then. It sends no drain to a runner
// without https.
func (d *CodeDrainer) drainThenDelete(rec *store.SandboxRecord) {
	ctx, cancel := context.WithDeadline(d.ctx, drainDeadline(rec))
	defer cancel()
	drainURL, ok := runnerDrainURL(rec)
	if !ok {
		slog.Error("code sandbox drain needs an https runner", "sandbox_id", rec.ID, "runner_id", rec.RunnerID)
	}
	for ok && ctx.Err() == nil {
		if d.sandboxDrained(ctx, rec.ID, drainURL) && d.deleteDrained(ctx, rec) {
			return
		}
		pause(ctx, codeDrainRetryPause)
	}
}

// runnerDrainURL returns the URL of the drain route of rec on its runner. It
// returns false when rec has no https runner base, because the drain holds
// the runner API key.
func runnerDrainURL(rec *store.SandboxRecord) (string, bool) {
	base, ok := runnerHTTPSBase(rec)
	if !ok {
		return "", false
	}
	drainURL := url.URL{Scheme: base.Scheme, Host: base.Host, Path: "/sandboxes/" + rec.ID + "/drain"}
	return drainURL.String(), true
}

// drainDeadline returns the time from which the drain timeout sweep deletes
// rec.
func drainDeadline(rec *store.SandboxRecord) time.Time {
	return time.Unix(rec.DrainingSince, 0).Add(codeDrainTimeout)
}

// sandboxDrained sends one drain to drainURL and waits for the answer. It
// reports whether a delete stops no work: the daemon has drained, or the
// runner no longer has the sandbox.
func (d *CodeDrainer) sandboxDrained(ctx context.Context, sandboxID, drainURL string) bool {
	status, gone := d.requestDrain(ctx, drainURL)
	drained := status == http.StatusNoContent || gone
	if !drained && ctx.Err() == nil {
		slog.Debug("code sandbox drain failed", "sandbox_id", sandboxID, "status", status)
	}
	return drained
}

// requestDrain sends one drain to drainURL. It returns the status code of the
// answer, or 0 when no answer came, and whether the runner reports the
// sandbox as gone.
func (d *CodeDrainer) requestDrain(ctx context.Context, drainURL string) (status int, gone bool) {
	// No body, so the daemon sees when the drainer goes away.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, drainURL, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("X-Api-Key", d.config.RunnerAPIKey)
	resp, err := d.runner.Do(req)
	if err != nil {
		return 0, false
	}
	_ = resp.Body.Close()
	return resp.StatusCode, sandboxproxy.RunnerReportsSandboxGone(resp)
}

// deleteDrained deletes the sandbox if its record is still draining. It
// returns false if the delete failed or did not start.
func (d *CodeDrainer) deleteDrained(ctx context.Context, rec *store.SandboxRecord) bool {
	if d.deleteSlots.Acquire(ctx, 1) != nil {
		return false
	}
	defer d.deleteSlots.Release(1)
	deleted, err := deleteCodeSandbox(ctx, d.store, d.registry, d.config, rec.ID, (*store.SandboxRecord).IsDraining)
	if err != nil && ctx.Err() == nil {
		slog.Error("delete drained code sandbox failed", "sandbox_id", rec.ID, "runner_id", rec.RunnerID, "error", err)
	}
	if deleted != nil {
		logSandboxDeleted(rec.ID, rec.RunnerID, "drained")
		d.metrics.ObserveCodeDrainEnded(metrics.CodeDrainResultDrained)
	}
	return err == nil
}

// pause waits for d or until ctx ends.
func pause(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
